// Package stale signs out devices that can no longer get pushes, and
// deletes accounts left with none: the daily stale-account sweep.
//
// A push app is closed most of the time, so "hasn't opened the app" says
// nothing. What counts:
//   - a push token the push service rejects (the app is gone): the device
//     is signed out after DeadAfter. Tokens that haven't had a push
//     accepted lately get a check push, which shows nothing, to find out;
//   - notifications turned off on the device for NotifOffAfter;
//   - a device with no token that was never rejected (it never had one) is
//     signed out once its session has ended too;
//   - an account with no device left and no one signed in is deleted.
//
// With Approve, what's due waits for an admin to approve it from the
// report's push (Apply); the rest (rejected tokens) is still done.
//
// Until Enabled, it only reports what it would do. Check pushes are still
// sent, so the report can say which tokens are dead; an accepted one is
// recorded (a push went through, as for any push), a rejection isn't.
// (Pushes Courier sends anyway still clear rejected tokens, as they always
// have.)
package stale

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	lockKey   = "sweep:lock"
	// lockTTL outlasts any run; a crashed one frees it after.
	lockTTL = 10 * time.Minute
)

var (
	// ErrStale: what was approved isn't the latest report any more.
	ErrStale = errors.New("the report changed since: the latest one has what's waiting")
	// ErrBusy: a sweep is running.
	ErrBusy = errors.New("a sweep is running")
	// ErrNothing: the report has nothing waiting for approval.
	ErrNothing = errors.New("nothing to approve")
)

// Sweeper holds what the sweep needs from the server.
type Sweeper struct {
	Reg *registry.Registry
	RDB *redis.Client
	// DIDs lists the registered accounts.
	DIDs func(ctx context.Context) ([]string, error)
	// Live returns the account's unexpired sessions by SessionHash, true
	// for web ones (oauth.SessionStore.Live).
	Live func(ctx context.Context, did string) (map[string]bool, error)
	// EndSession ends a session by SessionHash.
	EndSession func(ctx context.Context, did, hash string) (bool, error)
	// OnDelete runs after an account is deleted (stop watching it).
	OnDelete func(did string)
	// Check sends a check push to the device and returns the push
	// service's answer. It stores nothing: the sweep does, when Enabled.
	Check func(ctx context.Context, did string, d registry.Device) CheckResult
	// Notify tells the admins what changed (a push to them).
	Notify func(Notice)
	// Enabled: act. Otherwise only report.
	Enabled bool
	// Approve: when Enabled, sign out and delete only what an admin
	// approved (Apply).
	Approve bool
	Now     func() time.Time

	// allow: during Apply, the entries approved (entryKey).
	allow map[string]bool
}

// Notice is what the admins' push says.
type Notice struct {
	Summary string
	// Lines: one per entry due now ("delete account alice.test: ...").
	Lines []string
	// Sig names the report; Apply takes it back. Pending > 0: the push can
	// offer to approve.
	Sig     string
	Pending int
}

// CheckResult is what the push service said about a check push.
type CheckResult int

const (
	// CheckNotSent: nothing was sent (no push service set up).
	CheckNotSent CheckResult = iota
	// CheckAccepted: delivered, so the token works.
	CheckAccepted
	// CheckUnknown: validated without delivering (an FCM dry run), which
	// doesn't prove the app is still installed.
	CheckUnknown
	// CheckDead: rejected as unregistered: the app is gone.
	CheckDead
	// CheckFailed: an error that says nothing about the token.
	CheckFailed
)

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
	// Pending: due, waiting for an admin's approval.
	Pending bool `json:"pending,omitempty"`
}

func entryKey(did, device, action string) string { return did + "|" + device + "|" + action }

// Report is what one run found.
type Report struct {
	At      int64 `json:"at"`
	DryRun  bool  `json:"dryRun"`
	Checked int   `json:"checked"` // check pushes that reached a push service for a phone (not FCM dry runs)
	// Users is how many accounts there are after this run: those it
	// deleted aren't counted.
	Users   int     `json:"users"`
	Entries []Entry `json:"entries"`
}

// Due counts the device and account entries due now (and not waiting
// for approval).
func (r *Report) Due() (devices, accounts int) {
	for _, e := range r.Entries {
		if e.On > r.At || e.Pending {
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

// Pending counts the entries waiting for approval.
func (r *Report) Pending() int {
	n := 0
	for _, e := range r.Entries {
		if e.Pending {
			n++
		}
	}
	return n
}

// mayAct says whether the sweep may carry out the entry now.
func (s *Sweeper) mayAct(key string) bool {
	switch {
	case !s.Enabled:
		return false
	case s.allow != nil:
		return s.allow[key]
	default:
		return !s.Approve
	}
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
	unlock, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return s.run(ctx)
}

// lock takes the sweep lock, or ErrBusy. The unlock only frees it while
// it's still this run's: one that outlasted lockTTL mustn't free the next
// run's.
func (s *Sweeper) lock(ctx context.Context) (func(), error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(buf)
	ok, err := s.RDB.SetNX(ctx, lockKey, token, lockTTL).Result()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrBusy
	}
	return func() {
		unlockScript.Run(context.WithoutCancel(ctx), s.RDB, []string{lockKey}, token)
	}, nil
}

var unlockScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end
return 0
`)

// Apply carries out what the report named by sig has waiting for
// approval, as far as it still holds: an account someone signed back in to
// is kept. A newer report than sig: ErrStale, and the admins get it.
func (s *Sweeper) Apply(ctx context.Context, sig string) (*Report, error) {
	unlock, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	cur, err := s.RDB.Get(ctx, sigKey).Result()
	if err != nil && err != redis.Nil {
		return nil, err
	}
	if sig == "" || cur != sig {
		return nil, ErrStale
	}
	last, err := LastReport(ctx, s.RDB)
	if err != nil {
		return nil, err
	}
	allow := map[string]bool{}
	if last != nil {
		for _, e := range last.Entries {
			if e.Pending {
				allow[entryKey(e.DID, e.Device, e.Action)] = true
			}
		}
	}
	if len(allow) == 0 {
		return nil, ErrNothing
	}
	t := *s
	t.allow = allow
	return t.run(ctx)
}

func (s *Sweeper) run(ctx context.Context) (*Report, error) {
	now := s.now()
	rep := &Report{At: now.Unix(), DryRun: !s.Enabled, Entries: []Entry{}}
	dids, err := s.DIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing accounts: %w", err)
	}
	// A token shared by accounts (one phone, two accounts) is checked once.
	checks := map[string]CheckResult{}
	for _, did := range dids {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err := s.account(ctx, did, now, rep, checks); err != nil {
			log.Printf("sweep: %s: %v", did, err)
		}
	}
	sort.SliceStable(rep.Entries, func(i, j int) bool { return rep.Entries[i].On < rep.Entries[j].On })
	rep.Users = len(dids)
	if s.Enabled {
		_, deleted := rep.Due()
		rep.Users -= deleted
	}
	s.store(ctx, rep)
	return rep, nil
}

func (s *Sweeper) account(ctx context.Context, did string, now time.Time, rep *Report, checks map[string]CheckResult) error {
	devs, err := s.Reg.Devices(ctx, did)
	if err != nil {
		return err
	}
	live, err := s.Live(ctx, did)
	if err != nil {
		return err // not knowing who's signed in, leave the account be
	}

	// Tokens not heard from lately get a check first. Its answer goes into
	// this run's view of the device; it's stored only when Enabled.
	for i, d := range devs {
		if d.Token == "" || time.Unix(d.PushedAt, 0).After(now.Add(-CheckAfter)) {
			continue
		}
		if d.Platform == "unifiedpush" && !d.Checks {
			continue // no dry run, and an older app would show it
		}
		res, seen := checks[d.Token]
		if !seen {
			res = s.Check(ctx, did, d)
			checks[d.Token] = res
			if res == CheckAccepted || res == CheckDead {
				rep.Checked++
			}
		}
		switch res {
		case CheckAccepted:
			if !seen {
				if err := s.Reg.MarkPushed(ctx, d.Token); err != nil {
					log.Printf("sweep: marking %s's %s pushed: %v", did, d.ID, err)
				}
			}
		case CheckDead:
			if s.Enabled && !seen {
				if err := s.Reg.RemoveByToken(ctx, d.Token); err != nil {
					log.Printf("sweep: clearing %s's dead token: %v", did, err)
				}
			}
			devs[i].Token, devs[i].DeadSince = "", now.Unix()
		}
	}

	handle := ""
	if u, err := s.Reg.GetUser(ctx, did); err == nil && u.Handle != did {
		handle = u.Handle
	}
	var lastGone, lastSince int64 // when the last device goes; when its reason began
	allGo := true
	going := map[string]bool{} // sessions of devices on their way out
	var due []registry.Device
	devicePending := false
	for _, d := range devs {
		e, ok := deviceEntry(d, now, live)
		if !ok {
			allGo = false
			continue
		}
		e.DID, e.Handle = did, handle
		if e.On <= now.Unix() && s.Enabled && !s.mayAct(entryKey(did, d.ID, e.Action)) {
			e.Pending = true
			devicePending = true
		}
		rep.Entries = append(rep.Entries, e)
		if d.Session != "" {
			going[d.Session] = true
		}
		if e.On > lastGone {
			lastGone = e.On
		}
		if e.Since > lastSince {
			lastSince = e.Since
		}
		if e.On <= now.Unix() && !e.Pending {
			due = append(due, d)
		}
	}
	// Anyone still signed in keeps the account: on the web, or in an app
	// that hasn't registered a device yet. Sessions of devices being
	// signed out don't count; they end with them.
	signedIn := false
	for hash := range live {
		signedIn = signedIn || !going[hash]
	}
	deleteAccount := allGo && !signedIn
	if deleteAccount {
		on, since := lastGone, lastSince
		if on == 0 {
			on = now.Unix() // no devices at all
		}
		reason := "no device left, no one signed in"
		if len(devs) == 0 {
			reason = "no device, no one signed in"
		}
		// Since: when the last device's reason began (0 with no devices:
		// unknown).
		e := Entry{DID: did, Handle: handle, Action: "delete account", Reason: reason, Since: since, On: on}
		// A device on it waiting for approval holds the account too:
		// deleting it would take that device with it.
		if on <= now.Unix() && s.Enabled && (devicePending || !s.mayAct(entryKey(did, "", e.Action))) {
			e.Pending = true
			deleteAccount = false
		}
		rep.Entries = append(rep.Entries, e)
	}
	if !s.Enabled {
		return nil
	}

	if deleteAccount && lastGone <= now.Unix() {
		// Sessions first: ending one looks it up in the account's
		// session list, which Unregister deletes.
		for hash := range live {
			if _, err := s.EndSession(ctx, did, hash); err != nil {
				return err
			}
		}
		if err := s.Reg.Unregister(ctx, did); err != nil {
			return err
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

// deviceEntry says whether the device is on its way out, and when. live
// is the account's sessions by hash.
func deviceEntry(d registry.Device, now time.Time, live map[string]bool) (Entry, bool) {
	e := Entry{Device: d.ID, Name: d.Name, Platform: d.Platform, Action: "sign out device"}
	switch {
	case d.Token == "" && d.DeadSince > 0:
		e.Reason = "push token rejected"
		e.Since, e.On = d.DeadSince, time.Unix(d.DeadSince, 0).Add(DeadAfter).Unix()
	case d.NotifOffSince > 0:
		e.Reason = "notifications turned off"
		e.Since, e.On = d.NotifOffSince, time.Unix(d.NotifOffSince, 0).Add(NotifOffAfter).Unix()
	case d.Token == "":
		// Never had a token (no push service set up yet), or lost it
		// before rejections were dated: kept while still signed in.
		if _, signedIn := live[d.Session]; d.Session != "" && signedIn {
			return e, false
		}
		e.Reason = "no push token, no longer signed in"
		e.Since, e.On = d.LastSeen, now.Unix()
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

	// What it lists (and how many users), not when it ran: the same again
	// says nothing new.
	var b strings.Builder
	fmt.Fprintf(&b, "%v|%d|", rep.DryRun, rep.Users)
	for _, e := range rep.Entries {
		fmt.Fprintf(&b, "%s/%s/%s/%v/%v;", e.DID, e.Device, e.Action, e.On <= rep.At, e.Pending)
	}
	sum := sha256.Sum256([]byte(b.String()))
	sig := hex.EncodeToString(sum[:8])
	old, _ := s.RDB.GetSet(ctx, sigKey, sig).Result()
	acted := s.Enabled && devices+accounts > 0
	if s.Notify != nil && (acted || sig != old) {
		n := Notice{Summary: summary, Sig: sig, Pending: rep.Pending()}
		for _, e := range rep.Entries {
			if e.On <= rep.At {
				n.Lines = append(n.Lines, e.Line())
			}
		}
		s.Notify(n)
	}
}

// Line describes the entry in a few words, for the admins' push.
func (e Entry) Line() string {
	who := e.Handle
	if who == "" {
		who = e.DID
	}
	if e.Device == "" {
		return fmt.Sprintf("delete %s: %s", who, e.Reason)
	}
	dev := e.Name
	if dev == "" {
		dev = e.Platform
	}
	return fmt.Sprintf("sign out %s's %s: %s", who, dev, e.Reason)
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
	if p := rep.Pending(); p > 0 {
		s += fmt.Sprintf("; %d waiting for your approval", p)
	}
	if rep.Checked > 0 {
		s += fmt.Sprintf("; %d check push(es)", rep.Checked)
	}
	if rep.Users > 0 {
		s += fmt.Sprintf("; %d user(s) in all", rep.Users)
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
				// Not done: free the day for the next try (an hour on).
				log.Printf("sweep: %v", err)
				s.RDB.Del(context.Background(), day)
			}
		}
		timer.Reset(time.Hour)
	}
}
