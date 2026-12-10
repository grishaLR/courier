// Package stale signs out devices that can no longer get pushes, and
// deletes accounts left with none: the daily stale-account sweep.
//
// A push app is closed most of the time, so "hasn't opened the app" says
// nothing. What counts:
//   - a push token the push service rejects (the app is gone): the device
//     is signed out after DeadAfter. Tokens that haven't had a push
//     accepted lately get a check push, which shows nothing, to find out;
//   - notifications turned off on the device for NotifOffAfter;
//   - an account with no device left and no web session is deleted, by the
//     same rule as signing out of the last device.
//
// Until Enabled, it only reports what it would do.
package stale

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/grishalr/courier-social/internal/registry"
	"github.com/redis/go-redis/v9"
)

const (
	// DeadAfter: how long a device keeps its sign-in after its token dies
	// (an app opened in that time registers again).
	DeadAfter = 7 * 24 * time.Hour
	// NotifOffAfter: how long notifications can be off before the device
	// is signed out.
	NotifOffAfter = 14 * 24 * time.Hour
	// CheckAfter: a token with no push accepted for this long gets a check.
	CheckAfter = 7 * 24 * time.Hour

	reportKey = "sweep:report"
	sigKey    = "sweep:report:sig"
)

// Sweeper holds what the sweep needs from the server.
type Sweeper struct {
	Reg *registry.Registry
	RDB *redis.Client
	// DIDs lists the registered accounts.
	DIDs func() []string
	// Live returns the account's unexpired sessions by SessionHash, true
	// for web ones (oauth.SessionStore.Live).
	Live func(ctx context.Context, did string) (map[string]bool, error)
	// EndSession ends a session by SessionHash.
	EndSession func(ctx context.Context, did, hash string) (bool, error)
	// OnDelete runs after an account is deleted (stop watching it).
	OnDelete func(did string)
	// Check sends a check push to the device and waits for the push
	// service's answer, recording it (a dead token is cleared).
	Check func(ctx context.Context, did string, d registry.Device)
	// Notify tells the admins what changed (a push to them).
	Notify func(summary string)
	// Enabled: act. Otherwise only report.
	Enabled bool
	Now     func() time.Time
}

// Entry is one thing the sweep does, or would do.
type Entry struct {
	DID    string `json:"did"`
	Handle string `json:"handle,omitempty"`
	// Device is empty for the account itself.
	Device   string `json:"device,omitempty"`
	Name     string `json:"name,omitempty"`
	Platform string `json:"platform,omitempty"`
	Action   string `json:"action"` // "sign out device" or "delete account"
	Reason   string `json:"reason"`
	// Since: when the reason began. On: when it happens (unix seconds);
	// later than At: scheduled.
	Since int64 `json:"since"`
	On    int64 `json:"on"`
}

// Report is what one run found.
type Report struct {
	At      int64   `json:"at"`
	DryRun  bool    `json:"dryRun"`
	Checked int     `json:"checked"` // check pushes sent
	Entries []Entry `json:"entries"`
}

// Due counts the device and account entries due now.
func (r *Report) Due() (devices, accounts int) {
	for _, e := range r.Entries {
		if e.On > r.At {
			continue
		}
		if e.Device == "" {
			accounts++
		} else {
			devices++
		}
	}
	return
}

func (s *Sweeper) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Run sweeps every account once, stores the report and, when it changed,
// tells the admins.
func (s *Sweeper) Run(ctx context.Context) (*Report, error) {
	now := s.now()
	rep := &Report{At: now.Unix(), DryRun: !s.Enabled, Entries: []Entry{}}
	for _, did := range s.DIDs() {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err := s.account(ctx, did, now, rep); err != nil {
			log.Printf("sweep: %s: %v", did, err)
		}
	}
	sort.SliceStable(rep.Entries, func(i, j int) bool { return rep.Entries[i].On < rep.Entries[j].On })
	s.store(ctx, rep)
	return rep, nil
}

func (s *Sweeper) account(ctx context.Context, did string, now time.Time, rep *Report) error {
	devs, err := s.Reg.Devices(ctx, did)
	if err != nil {
		return err
	}
	// Tokens not heard from lately get a check first; its answer (a dead
	// token is cleared) is in the devices read again below.
	checked := false
	for _, d := range devs {
		if d.Token == "" || time.Unix(d.PushedAt, 0).After(now.Add(-CheckAfter)) {
			continue
		}
		if d.Platform == "unifiedpush" && !d.Checks {
			continue // no dry run, and an older app would show it
		}
		s.Check(ctx, did, d)
		rep.Checked++
		checked = true
	}
	if checked {
		if devs, err = s.Reg.Devices(ctx, did); err != nil {
			return err
		}
	}
	// Not knowing who's signed in on the web, leave the account be.
	live, err := s.Live(ctx, did)
	if err != nil {
		return err
	}
	web := false
	for _, isWeb := range live {
		web = web || isWeb
	}

	handle := ""
	if u, err := s.Reg.GetUser(ctx, did); err == nil && u.Handle != did {
		handle = u.Handle
	}
	var lastGone int64 // when the last device goes; 0: one stays
	allGo := true
	var due []registry.Device
	for _, d := range devs {
		e, ok := deviceEntry(d, now)
		if !ok {
			allGo = false
			continue
		}
		e.DID, e.Handle = did, handle
		rep.Entries = append(rep.Entries, e)
		if e.On > lastGone {
			lastGone = e.On
		}
		if e.On <= now.Unix() {
			due = append(due, d)
		}
	}
	deleteAccount := allGo && !web
	if deleteAccount {
		on := lastGone
		if on == 0 {
			on = now.Unix() // no devices at all
		}
		reason := "no device left, not signed in on the web"
		if len(devs) == 0 {
			reason = "no device, not signed in on the web"
		}
		rep.Entries = append(rep.Entries, Entry{DID: did, Handle: handle, Action: "delete account", Reason: reason, Since: on, On: on})
	}
	if !s.Enabled {
		return nil
	}

	if deleteAccount && lastGone <= now.Unix() {
		if err := s.Reg.Unregister(ctx, did); err != nil {
			return err
		}
		for hash := range live {
			s.EndSession(ctx, did, hash)
		}
		if s.OnDelete != nil {
			s.OnDelete(did)
		}
		log.Printf("sweep: deleted %s", did)
		return nil
	}
	for _, d := range due {
		if _, err := s.Reg.RemoveDevice(ctx, did, d.ID); err != nil {
			return err
		}
		if d.Session != "" {
			s.EndSession(ctx, did, d.Session)
		}
		log.Printf("sweep: signed out %s's device %s", did, d.ID)
	}
	return nil
}

// deviceEntry says whether the device is on its way out, and when.
func deviceEntry(d registry.Device, now time.Time) (Entry, bool) {
	e := Entry{Device: d.ID, Name: d.Name, Platform: d.Platform, Action: "sign out device"}
	switch {
	case d.Token == "":
		since := d.DeadSince
		if since == 0 {
			since = d.LastSeen // cleared before dead times were kept
		}
		e.Reason = "no working push token"
		e.Since, e.On = since, time.Unix(since, 0).Add(DeadAfter).Unix()
	case d.NotifOffSince > 0:
		e.Reason = "notifications turned off"
		e.Since, e.On = d.NotifOffSince, time.Unix(d.NotifOffSince, 0).Add(NotifOffAfter).Unix()
	default:
		return e, false
	}
	if e.On < now.Unix() {
		e.On = now.Unix()
	}
	return e, true
}

// store keeps the report and tells the admins when what it lists changed.
func (s *Sweeper) store(ctx context.Context, rep *Report) {
	data, err := json.Marshal(rep)
	if err != nil {
		return
	}
	if err := s.RDB.Set(ctx, reportKey, data, 0).Err(); err != nil {
		log.Printf("sweep: storing report: %v", err)
	}
	devices, accounts := rep.Due()
	summary := Summary(rep)
	log.Printf("sweep: %s", summary)

	// What it lists, not when it ran: the same list again says nothing new.
	var b strings.Builder
	fmt.Fprintf(&b, "%v|", rep.DryRun)
	for _, e := range rep.Entries {
		fmt.Fprintf(&b, "%s/%s/%s/%v;", e.DID, e.Device, e.Action, e.On <= rep.At)
	}
	sum := sha256.Sum256([]byte(b.String()))
	sig := hex.EncodeToString(sum[:8])
	old, _ := s.RDB.GetSet(ctx, sigKey, sig).Result()
	acted := s.Enabled && devices+accounts > 0
	if s.Notify != nil && (acted || (sig != old && len(rep.Entries) > 0)) {
		s.Notify(summary)
	}
}

// Summary is one line for the admins' push and the log.
func Summary(rep *Report) string {
	devices, accounts := rep.Due()
	later := 0
	for _, e := range rep.Entries {
		if e.On > rep.At {
			later++
		}
	}
	verb, del := "signed out", "deleted"
	if rep.DryRun {
		verb, del = "would sign out", "delete"
	}
	s := fmt.Sprintf("%s %d device(s), %s %d account(s)", verb, devices, del, accounts)
	if later > 0 {
		s += fmt.Sprintf("; %d more scheduled", later)
	}
	if rep.Checked > 0 {
		s += fmt.Sprintf("; %d check push(es)", rep.Checked)
	}
	if rep.DryRun {
		return "Dry run: " + s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// LastReport reads the stored report, or nil.
func LastReport(ctx context.Context, rdb *redis.Client) (*Report, error) {
	data, err := rdb.Get(ctx, reportKey).Bytes()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rep Report
	return &rep, json.Unmarshal(data, &rep)
}

// RunDaily runs the sweep a couple of minutes after start, then once a day
// across all machines (the first to claim the day runs it).
func (s *Sweeper) RunDaily(ctx context.Context) {
	timer := time.NewTimer(2 * time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		// The mode is part of the claim: switching it on runs at once.
		day := fmt.Sprintf("sweep:run:%s:%v", s.now().UTC().Format("2006-01-02"), s.Enabled)
		if ok, err := s.RDB.SetNX(ctx, day, "1", 48*time.Hour).Result(); err == nil && ok {
			if _, err := s.Run(ctx); err != nil {
				log.Printf("sweep: %v", err)
			}
		}
		timer.Reset(time.Hour)
	}
}
