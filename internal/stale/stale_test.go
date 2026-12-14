package stale

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/redis/go-redis/v9"
)

// now is the real time: the registry stamps pushes and rejections with it.
var now = time.Now().Truncate(time.Second)

const day = 24 * time.Hour

type fixture struct {
	t        *testing.T
	rdb      *redis.Client
	reg      *registry.Registry
	s        *Sweeper
	web      map[string]bool   // did -> has a web session
	app      map[string]string // did -> an app session's hash
	dead     map[string]bool   // tokens the push service rejects
	checked  []string
	ended    []string
	orphaned []string // sessions ended after their account was gone
	deleted  []string
	notified []string
	notices  []Notice
}

func setup(t *testing.T) *fixture {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	f := &fixture{t: t, rdb: rdb, reg: registry.New(rdb), web: map[string]bool{}, app: map[string]string{}, dead: map[string]bool{}}
	f.s = &Sweeper{
		Reg:  f.reg,
		RDB:  rdb,
		DIDs: f.reg.GetWatchedDIDs,
		Live: func(_ context.Context, did string) (map[string]bool, error) {
			live := map[string]bool{}
			if f.web[did] {
				live["web-hash"] = true
			}
			if h := f.app[did]; h != "" {
				live[h] = false
			}
			return live, nil
		},
		EndSession: func(ctx context.Context, did, hash string) (bool, error) {
			// The real one finds the session in the account's list, which
			// deleting the account removes.
			if _, err := f.reg.GetUser(ctx, did); err != nil {
				f.orphaned = append(f.orphaned, hash)
				return false, nil
			}
			f.ended = append(f.ended, hash)
			return true, nil
		},
		OnDelete: func(did string) { f.deleted = append(f.deleted, did) },
		Check: func(_ context.Context, _ string, d registry.Device) CheckResult {
			f.checked = append(f.checked, d.ID)
			if f.dead[d.Token] {
				return CheckDead
			}
			return CheckAccepted
		},
		Notify: func(n Notice) {
			f.notified = append(f.notified, n.Summary)
			f.notices = append(f.notices, n)
		},
		Now: func() time.Time { return now },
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
	if len(f.notified) != 1 || f.notified[0] != "Dry run: would sign out 1 device(s), delete 1 account(s); 1 user(s) in all" {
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
	if e.Device != "old" || e.Since != now.Unix() || e.On-e.Since != int64(DeadAfter/time.Second) {
		t.Fatalf("entry: %+v", e)
	}
	// A dry run stores nothing: the token is still there.
	for _, d := range f.devices("did:a") {
		if d.ID == "old" && (d.Token != "old-tok" || d.DeadSince != 0) {
			t.Fatalf("dry run cleared the token: %+v", d)
		}
	}
	// Switched on, the answer is kept.
	f.s.Enabled = true
	f.run()
	for _, d := range f.devices("did:a") {
		if d.ID == "old" && (d.Token != "" || d.DeadSince == 0) {
			t.Fatalf("not cleared: %+v", d)
		}
		if d.ID == "busy" && d.PushedAt == 0 {
			t.Fatalf("busy: %+v", d)
		}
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
	f.app["did:a"] = "s1" // the dead device's session, still live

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
	if len(f.notified) != 1 || f.notified[0] != "Signed out 4 device(s), deleted 1 account(s); 2 user(s) in all" {
		t.Fatalf("notified: %q", f.notified)
	}
	ended := map[string]bool{}
	for _, h := range f.ended {
		ended[h] = true
	}
	if !ended["s3"] || !ended["s1"] || len(f.orphaned) != 0 {
		t.Fatalf("sessions ended %v, after the account was gone %v", f.ended, f.orphaned)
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
	if Summary(rep) != "Dry run: would sign out 0 device(s), delete 0 account(s); 2 more scheduled; 1 user(s) in all" {
		t.Fatalf("summary: %q", Summary(rep))
	}
}

// Someone signed in on the app who hasn't registered a device yet keeps
// the account; so does a device with no token that was never rejected,
// while its session lives.
func TestSignedInKeepsAccount(t *testing.T) {
	f := setup(t)
	f.s.Enabled = true
	f.account("did:new", "new.test")
	f.app["did:new"] = "fresh-session"
	f.account("did:up", "up.test", registry.Device{ID: "pixel", Platform: "unifiedpush", Session: "up-s", LastSeen: ago(30 * day)})
	f.app["did:up"] = "up-s"
	rep := f.run()
	if len(rep.Entries) != 0 || len(f.deleted) != 0 {
		t.Fatalf("report: %+v, deleted %v", rep.Entries, f.deleted)
	}
	// Its session gone, the tokenless device goes, and the account with it.
	delete(f.app, "did:up")
	f.run()
	if len(f.deleted) != 1 || f.deleted[0] != "did:up" {
		t.Fatalf("deleted: %v", f.deleted)
	}
}

// A device that registered with notifications off and no token yet gets
// the 14 days, not the 7 for a rejected token.
func TestNoTokenWithNotificationsOff(t *testing.T) {
	f := setup(t)
	f.account("did:a", "a.test", registry.Device{ID: "phone", Platform: "android", Session: "s", NotifOffSince: ago(day)})
	f.app["did:a"] = "s"
	rep := f.run()
	if len(rep.Entries) == 0 || rep.Entries[0].On != ago(day)+int64(NotifOffAfter/time.Second) {
		t.Fatalf("entries: %+v", rep.Entries)
	}
}

// No push service: nothing is sent, so nothing is counted.
func TestUnsentChecksArentCounted(t *testing.T) {
	f := setup(t)
	f.s.Check = func(context.Context, string, registry.Device) CheckResult { return CheckNotSent }
	f.account("did:a", "a.test", registry.Device{ID: "p", Token: "t", Platform: "ios"})
	if rep := f.run(); rep.Checked != 0 {
		t.Fatalf("checked %d", rep.Checked)
	}
}

// A failed read of the accounts is an error, not an empty run.
func TestAccountListError(t *testing.T) {
	f := setup(t)
	f.s.DIDs = func(context.Context) ([]string, error) { return nil, context.DeadlineExceeded }
	if _, err := f.s.Run(context.Background()); err == nil {
		t.Fatal("no error")
	}
}

// One phone with two accounts is checked once; FCM dry runs aren't counted
// as reaching a phone.
func TestCheckCounting(t *testing.T) {
	f := setup(t)
	for _, did := range []string{"did:a", "did:b"} {
		f.account(did, "", registry.Device{ID: "phone", Token: "shared", Platform: "ios"})
	}
	f.account("did:c", "", registry.Device{ID: "pixel", Token: "fcm", Platform: "android"})
	f.s.Check = func(_ context.Context, _ string, d registry.Device) CheckResult {
		f.checked = append(f.checked, d.Token)
		if d.Token == "fcm" {
			return CheckUnknown
		}
		return CheckAccepted
	}
	rep := f.run()
	if len(f.checked) != 2 || rep.Checked != 1 {
		t.Fatalf("checked %v, counted %d", f.checked, rep.Checked)
	}
	// Accepted checks are recorded even in a dry run: not checked again.
	f.checked = nil
	f.run()
	if len(f.checked) != 1 || f.checked[0] != "fcm" {
		t.Fatalf("second run checked %v", f.checked)
	}
}

// Approve: what's due waits for an admin; approving the report carries it
// out, once.
func TestApproveWaits(t *testing.T) {
	f := setup(t)
	f.s.Enabled, f.s.Approve = true, true
	f.account("did:a", "a.test", registry.Device{ID: "gone", Platform: "ios", DeadSince: ago(8 * day)})
	f.account("did:b", "b.test", registry.Device{ID: "fine", Token: "f-tok", Platform: "ios", PushedAt: ago(time.Hour)})
	ctx := context.Background()

	rep := f.run()
	if len(f.deleted) != 0 || len(f.devices("did:a")) != 1 {
		t.Fatalf("acted without approval: deleted %v", f.deleted)
	}
	if rep.Pending() != 2 {
		t.Fatalf("pending %d: %+v", rep.Pending(), rep.Entries)
	}
	if len(f.notices) != 1 || f.notices[0].Pending != 2 || f.notices[0].Sig == "" || len(f.notices[0].Lines) != 2 {
		t.Fatalf("notices: %+v", f.notices)
	}
	if want := "Signed out 0 device(s), deleted 0 account(s); 2 waiting for your approval; 2 user(s) in all"; f.notified[0] != want {
		t.Fatalf("summary %q", f.notified[0])
	}
	if f.notices[0].Lines[1] != "delete a.test: no device left, no one signed in" {
		t.Fatalf("lines: %q", f.notices[0].Lines)
	}
	// The same report again: no new push.
	f.run()
	if len(f.notices) != 1 {
		t.Fatalf("pushed the same report again: %+v", f.notices)
	}

	sig := f.notices[0].Sig
	if _, err := f.s.Apply(ctx, "nope"); err != ErrStale {
		t.Fatalf("wrong sig: %v", err)
	}
	rep, err := f.s.Apply(ctx, sig)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 1 || f.deleted[0] != "did:a" {
		t.Fatalf("deleted: %v", f.deleted)
	}
	if rep.Pending() != 0 || !strings.HasPrefix(Summary(rep), "Signed out 1 device(s), deleted 1 account(s)") {
		t.Fatalf("after: %q", Summary(rep))
	}
	if _, err := f.s.Apply(ctx, sig); err == nil {
		t.Fatal("applied the same approval twice")
	}
	if len(f.devices("did:b")) != 1 {
		t.Fatal("did:b touched")
	}
}

// Approval covers only what was shown, as it still is: someone signed back
// in keeps their account; something newly due waits for the next report.
func TestApproveOnlyWhatStillHolds(t *testing.T) {
	f := setup(t)
	f.s.Enabled, f.s.Approve = true, true
	f.account("did:a", "a.test", registry.Device{ID: "gone", Platform: "ios", DeadSince: ago(8 * day)})
	f.account("did:b", "b.test", registry.Device{ID: "gone", Platform: "ios", DeadSince: ago(9 * day)})
	f.run()
	sig := f.notices[0].Sig

	f.web["did:a"] = true // signed back in on the web
	f.account("did:c", "c.test", registry.Device{ID: "gone", Platform: "ios", DeadSince: ago(8 * day)})
	rep, err := f.s.Apply(context.Background(), sig)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 1 || f.deleted[0] != "did:b" {
		t.Fatalf("deleted: %v", f.deleted)
	}
	if _, err := f.reg.GetUser(context.Background(), "did:c"); err != nil {
		t.Fatal("did:c deleted without approval")
	}
	if rep.Pending() != 2 { // did:c's device and account
		t.Fatalf("pending after: %+v", rep.Entries)
	}
	// did:a's device was approved and still due: it goes; the account,
	// signed in, stays.
	if len(f.devices("did:a")) != 0 {
		t.Fatal("did:a's dead device kept")
	}
	if _, err := f.reg.GetUser(context.Background(), "did:a"); err != nil {
		t.Fatal("did:a deleted while signed in")
	}
}

// One sweep at a time.
func TestBusy(t *testing.T) {
	f := setup(t)
	f.rdb.Set(context.Background(), lockKey, "1", time.Minute)
	if _, err := f.s.Run(context.Background()); err != ErrBusy {
		t.Fatalf("run: %v", err)
	}
	if _, err := f.s.Apply(context.Background(), "x"); err != ErrBusy {
		t.Fatalf("apply: %v", err)
	}
}

// An approved account deletion waits when one of its devices became due
// after the report: deleting the account would take that device too.
func TestApproveHoldsAccountWithUnapprovedDevice(t *testing.T) {
	f := setup(t)
	f.s.Enabled, f.s.Approve = true, true
	f.account("did:a", "a.test", registry.Device{ID: "gone", Platform: "ios", DeadSince: ago(8 * day)})
	f.run()
	sig := f.notices[0].Sig

	f.account("did:a", "a.test", registry.Device{ID: "late", Platform: "ios", DeadSince: ago(8 * day)})
	rep, err := f.s.Apply(context.Background(), sig)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 0 {
		t.Fatalf("deleted %v with an unapproved device on it", f.deleted)
	}
	devs := f.devices("did:a")
	if len(devs) != 1 || devs[0].ID != "late" {
		t.Fatalf("devices: %+v", devs)
	}
	if rep.Pending() != 2 { // "late" and the account
		t.Fatalf("pending: %+v", rep.Entries)
	}
}

// A run that outlasted its lock doesn't free the next run's.
func TestLockIsOwned(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	unlock, err := f.s.lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.rdb.Set(ctx, lockKey, "someone-else", time.Minute) // expired, retaken
	unlock()
	if v, _ := f.rdb.Get(ctx, lockKey).Result(); v != "someone-else" {
		t.Fatalf("freed another run's lock: %q", v)
	}
	f.rdb.Del(ctx, lockKey)
	unlock, _ = f.s.lock(ctx)
	unlock()
	if n, _ := f.rdb.Exists(ctx, lockKey).Result(); n != 0 {
		t.Fatal("own lock kept")
	}
}

// The report counts every account, and a new one is news: the admins hear
// of it even when there's nothing to sign out.
func TestUserCountIsReported(t *testing.T) {
	f := setup(t)
	f.account("did:a", "a.test", registry.Device{ID: "fine", Token: "f-tok", Platform: "ios", PushedAt: ago(time.Hour)})
	if rep := f.run(); rep.Users != 1 {
		t.Fatalf("users: %d", rep.Users)
	}
	f.account("did:b", "b.test", registry.Device{ID: "fine", Token: "g-tok", Platform: "ios", PushedAt: ago(time.Hour)})
	f.run()
	f.run() // the same again: nothing new to say
	want := []string{
		"Dry run: would sign out 0 device(s), delete 0 account(s); 1 user(s) in all",
		"Dry run: would sign out 0 device(s), delete 0 account(s); 2 user(s) in all",
	}
	if strings.Join(f.notified, "|") != strings.Join(want, "|") {
		t.Fatalf("notified: %q", f.notified)
	}
}
