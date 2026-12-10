package stale

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/redis/go-redis/v9"
)

// now is the real time: the registry stamps dead tokens with it.
var now = time.Now().Truncate(time.Second)

const day = 24 * time.Hour

type fixture struct {
	t        *testing.T
	rdb      *redis.Client
	reg      *registry.Registry
	s        *Sweeper
	web      map[string]bool // did -> has a web session
	dead     map[string]bool // tokens the push service rejects
	checked  []string
	ended    []string
	deleted  []string
	notified []string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	f := &fixture{t: t, rdb: rdb, reg: registry.New(rdb), web: map[string]bool{}, dead: map[string]bool{}}
	ctx := context.Background()
	f.s = &Sweeper{
		Reg: f.reg,
		RDB: rdb,
		DIDs: func() []string {
			d, _ := f.reg.GetWatchedDIDs(ctx)
			return d
		},
		Live: func(_ context.Context, did string) (map[string]bool, error) {
			if f.web[did] {
				return map[string]bool{"web-hash": true}, nil
			}
			return map[string]bool{}, nil
		},
		EndSession: func(_ context.Context, _, hash string) (bool, error) {
			f.ended = append(f.ended, hash)
			return true, nil
		},
		OnDelete: func(did string) { f.deleted = append(f.deleted, did) },
		Check: func(ctx context.Context, _ string, d registry.Device) {
			f.checked = append(f.checked, d.ID)
			if f.dead[d.Token] {
				f.reg.RemoveByToken(ctx, d.Token)
			} else {
				f.reg.MarkPushed(ctx, d.Token)
			}
		},
		Notify: func(s string) { f.notified = append(f.notified, s) },
		Now:    func() time.Time { return now },
	}
	return f
}

// account registers did with the given devices, stored as they are.
func (f *fixture) account(did, handle string, devs ...registry.Device) {
	ctx := context.Background()
	f.rdb.HSet(ctx, "user:"+did, "did", did, "handle", handle)
	f.rdb.SAdd(ctx, "watched_dids", did)
	for _, d := range devs {
		data, _ := json.Marshal(d)
		f.rdb.HSet(ctx, "devices:"+did, d.ID, data)
		if d.Token != "" {
			f.rdb.SAdd(ctx, "token_dids:"+d.Token, did)
		}
	}
}

func ago(d time.Duration) int64 { return now.Add(-d).Unix() }

func (f *fixture) devices(did string) []registry.Device {
	devs, err := f.reg.Devices(context.Background(), did)
	if err != nil {
		f.t.Fatal(err)
	}
	return devs
}

func (f *fixture) run() *Report {
	f.t.Helper()
	rep, err := f.s.Run(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return rep
}

// A dry run reports and changes nothing.
func TestDryRunChangesNothing(t *testing.T) {
	f := setup(t)
	f.account("did:a", "a.test", registry.Device{ID: "gone", Platform: "ios", LastSeen: ago(30 * day), DeadSince: ago(10 * day)})
	rep := f.run()
	if !rep.DryRun || len(rep.Entries) != 2 {
		t.Fatalf("report: %+v", rep)
	}
	if devs, acc := rep.Due(); devs != 1 || acc != 1 {
		t.Fatalf("due: %d devices, %d accounts", devs, acc)
	}
	if len(f.devices("did:a")) != 1 || len(f.deleted) != 0 {
		t.Fatal("a dry run changed something")
	}
	if len(f.notified) != 1 || f.notified[0] != "Dry run: would sign out 1 device(s), delete 1 account(s)" {
		t.Fatalf("notified: %q", f.notified)
	}
	// The same list again: no second push.
	f.run()
	if len(f.notified) != 1 {
		t.Fatalf("notified again: %q", f.notified)
	}
	stored, err := LastReport(context.Background(), f.rdb)
	if err != nil || stored == nil || len(stored.Entries) != 2 || stored.Entries[0].Handle != "a.test" {
		t.Fatalf("stored: %+v %v", stored, err)
	}
}

// A token not heard from in a week gets a check; a dead one starts the
// device's week of grace, and the account's deletion is scheduled with it.
func TestCheckFindsDeadToken(t *testing.T) {
	f := setup(t)
	f.dead["old-tok"] = true
	f.account("did:a", "a.test",
		registry.Device{ID: "old", Token: "old-tok", Platform: "ios", LastSeen: ago(60 * day)},
		registry.Device{ID: "busy", Token: "busy-tok", Platform: "ios", PushedAt: ago(time.Hour)},
	)
	rep := f.run()
	if len(f.checked) != 1 || f.checked[0] != "old" || rep.Checked != 1 {
		t.Fatalf("checked: %v", f.checked)
	}
	if len(rep.Entries) != 1 {
		t.Fatalf("entries: %+v", rep.Entries)
	}
	e := rep.Entries[0]
	if e.Device != "old" || e.Since < now.Unix() || e.On-e.Since != int64(DeadAfter/time.Second) {
		t.Fatalf("entry: %+v", e)
	}
	// busy keeps the account: nothing to delete.
}

// An older UnifiedPush app gets no check: it would show it.
func TestNoCheckForOlderUnifiedPush(t *testing.T) {
	f := setup(t)
	f.account("did:a", "a.test",
		registry.Device{ID: "up-old", Token: "https://up.example/1", Platform: "unifiedpush", P256dh: "k", Auth: "a"},
		registry.Device{ID: "up-new", Token: "https://up.example/2", Platform: "unifiedpush", P256dh: "k", Auth: "a", Checks: true},
	)
	f.run()
	if len(f.checked) != 1 || f.checked[0] != "up-new" {
		t.Fatalf("checked: %v", f.checked)
	}
}

// Switched on, it signs out due devices and ends their sessions; an
// account left with none and no web session is deleted.
func TestEnabledActs(t *testing.T) {
	f := setup(t)
	f.s.Enabled = true
	f.account("did:a", "a.test",
		registry.Device{ID: "gone", Platform: "ios", Session: "s1", DeadSince: ago(8 * day)},
		registry.Device{ID: "quiet", Token: "q-tok", Platform: "android", Session: "s2", PushedAt: ago(time.Hour), NotifOffSince: ago(15 * day)},
	)
	f.account("did:b", "b.test",
		registry.Device{ID: "gone", Platform: "ios", Session: "s3", DeadSince: ago(8 * day)},
		registry.Device{ID: "fine", Token: "f-tok", Platform: "ios", PushedAt: ago(time.Hour)},
	)
	f.account("did:c", "c.test", registry.Device{ID: "gone", Platform: "ios", DeadSince: ago(9 * day)})
	f.web["did:c"] = true

	rep := f.run()
	if rep.DryRun {
		t.Fatal("dry run")
	}
	if len(f.deleted) != 1 || f.deleted[0] != "did:a" {
		t.Fatalf("deleted: %v", f.deleted)
	}
	if _, err := f.reg.GetUser(context.Background(), "did:a"); err == nil {
		t.Fatal("did:a kept")
	}
	if devs := f.devices("did:b"); len(devs) != 1 || devs[0].ID != "fine" {
		t.Fatalf("did:b: %+v", devs)
	}
	// Signed in on the web: the device goes, the account stays.
	if len(f.devices("did:c")) != 0 {
		t.Fatal("did:c's device kept")
	}
	if _, err := f.reg.GetUser(context.Background(), "did:c"); err != nil {
		t.Fatal("did:c deleted while signed in on the web")
	}
	if len(f.notified) != 1 || f.notified[0] != "Signed out 4 device(s), deleted 1 account(s)" {
		t.Fatalf("notified: %q", f.notified)
	}
	ended := map[string]bool{}
	for _, h := range f.ended {
		ended[h] = true
	}
	if !ended["s3"] {
		t.Fatalf("did:b's removed device kept its session: %v", f.ended)
	}
}

// Notifications off for less than two weeks: scheduled, not due.
func TestNotificationsOffIsScheduled(t *testing.T) {
	f := setup(t)
	f.account("did:a", "a.test", registry.Device{ID: "phone", Token: "tok", Platform: "ios", PushedAt: ago(time.Hour), NotifOffSince: ago(3 * day)})
	rep := f.run()
	if d, a := rep.Due(); d+a != 0 || len(rep.Entries) != 2 {
		t.Fatalf("report: %+v", rep)
	}
	if want := ago(3*day) + int64(NotifOffAfter/time.Second); rep.Entries[0].On != want {
		t.Fatalf("on %d, want %d", rep.Entries[0].On, want)
	}
	if Summary(rep) != "Dry run: would sign out 0 device(s), delete 0 account(s); 2 more scheduled" {
		t.Fatalf("summary: %q", Summary(rep))
	}
}
