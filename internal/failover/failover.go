// Package failover starts a standby subscription while a primary one is
// down, and stops it once the primary has been back for a while.
//
// Courier uses it to cover Spacedust with Jetstream: when Spacedust has been
// down for DownAfter, a Jetstream subscription to the same collections starts
// from shortly before Spacedust dropped (Jetstream can replay), so the outage
// leaves no gap. Events seen twice are deduplicated by the caller.
//
// Gap covers the outages too short for that: each reconnect reports the
// stretch it missed, and a short replay runs until it is past the reconnect.
//
// It acts on disconnects only. A primary that stays connected but stops
// delivering isn't noticed, since a filtered subscription can be quiet for a
// long time without anything being wrong.
package failover

import (
	"log"
	"sync"
	"time"

	"github.com/grishalr/courier-social/internal/wsloop"
)

// Supervisor decides, on each Tick, whether the standby should run.
type Supervisor struct {
	// Name is used in logs, e.g. "spacedust".
	Name string
	// Primary reports the primary subscription's health.
	Primary func() wsloop.Health
	// Start starts the standby, replaying from since. It returns a function
	// that stops it and waits for it to finish, and one that reports how
	// far its replay has got (zero before the first event).
	Start func(since time.Time) (stop func(), position func() time.Time)
	// DownAfter is how long the primary must be down before the standby
	// starts. Default 2m.
	DownAfter time.Duration
	// UpAfter is how long the primary must be back before the standby
	// stops. Default 2m.
	UpAfter time.Duration
	// CatchUp is how far past the primary's reconnect the standby's replay
	// must get before it stops, since the primary starts from its
	// reconnect and the two clocks differ. Default 30s.
	CatchUp time.Duration
	// Lead starts the replay this long before the primary was marked down,
	// since a stalled connection is only noticed after its read timeout.
	// Default 1m.
	Lead time.Duration
	// ExactLead replaces Lead for a gap whose start is known exactly (a
	// reconnect the caller asked for), covering only clock differences.
	// Default 5s.
	ExactLead time.Duration
	// MaxReplay caps how far back the standby starts. Default 2h.
	MaxReplay time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu       sync.Mutex
	stop     func()
	position func() time.Time
	// until is when a short replay (from Gap) may stop: once its position
	// passes it. Zero for the standby that covers a long outage.
	until time.Time
}

// Run ticks every interval until done is closed, then stops the standby.
func (s *Supervisor) Run(interval time.Duration, done <-chan struct{}) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-done:
			s.mu.Lock()
			if s.stop != nil {
				s.stop()
				s.stop = nil
			}
			s.mu.Unlock()
			return
		case <-t.C:
			s.Tick()
		}
	}
}

// Tick starts or stops the standby according to the primary's health.
func (s *Supervisor) Tick() {
	now := s.now()
	h := s.Primary()

	s.mu.Lock()
	defer s.mu.Unlock()

	down := !h.Connected && !h.DownSince.IsZero() && now.Sub(h.DownSince) >= s.downAfter()

	if s.stop != nil && !s.until.IsZero() {
		switch {
		case down:
			// Down long enough while a short replay runs: it becomes the
			// standby. It started before this outage, so nothing is missed.
			log.Printf("failover: %s down since %s; keeping the gap replay as the standby",
				s.Name, h.DownSince.UTC().Format(time.RFC3339))
			s.until = time.Time{}
		case !s.position().Before(s.until):
			log.Printf("failover: %s gap replayed; stopping", s.Name)
			s.stop()
			s.stop, s.position, s.until = nil, nil, time.Time{}
		}
		return
	}

	switch {
	case s.stop == nil && down:
		since := h.DownSince.Add(-s.lead())
		if oldest := now.Add(-s.maxReplay()); since.Before(oldest) {
			since = oldest
		}
		log.Printf("failover: %s down since %s; starting standby from %s",
			s.Name, h.DownSince.UTC().Format(time.RFC3339), since.UTC().Format(time.RFC3339))
		s.stop, s.position = s.Start(since)
		s.until = time.Time{}

	case s.stop != nil && h.Connected && now.Sub(h.ConnectedSince) >= s.upAfter():
		// The primary resumes from its reconnect, not from where it
		// dropped, so the standby keeps going until its replay has passed
		// that point; stopping sooner would lose the rest of the outage.
		if pos := s.position(); pos.Before(h.ConnectedSince.Add(s.catchUp())) {
			return
		}
		log.Printf("failover: %s back since %s and standby caught up; stopping standby",
			s.Name, h.ConnectedSince.UTC().Format(time.RFC3339))
		s.stop()
		s.stop, s.position = nil, nil
	}
}

// Gap replays a stretch the primary missed, from Lead before from (ExactLead
// if exact) until the replay is CatchUp past to (the reconnect). If a replay
// is already running it covers this gap too and just runs a little longer.
// It may wait briefly for a Tick that is stopping a standby.
func (s *Supervisor) Gap(from, to time.Time, exact bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	until := to.Add(s.catchUp())
	if s.stop != nil {
		if !s.until.IsZero() && until.After(s.until) {
			s.until = until
		}
		return
	}
	lead := s.lead()
	if exact {
		lead = orDefault(s.ExactLead, 5*time.Second)
	}
	since := from.Add(-lead)
	if oldest := s.now().Add(-s.maxReplay()); since.Before(oldest) {
		since = oldest
	}
	log.Printf("failover: %s missed %s → %s; replaying from %s",
		s.Name, from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339), since.UTC().Format(time.RFC3339))
	s.stop, s.position = s.Start(since)
	s.until = until
}

// Covering reports whether a standby is covering a long outage (not a
// short gap replay), for /status.
func (s *Supervisor) Covering() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stop != nil && s.until.IsZero()
}

func (s *Supervisor) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Supervisor) downAfter() time.Duration { return orDefault(s.DownAfter, 2*time.Minute) }
func (s *Supervisor) upAfter() time.Duration   { return orDefault(s.UpAfter, 2*time.Minute) }
func (s *Supervisor) catchUp() time.Duration   { return orDefault(s.CatchUp, 30*time.Second) }
func (s *Supervisor) lead() time.Duration      { return orDefault(s.Lead, time.Minute) }
func (s *Supervisor) maxReplay() time.Duration { return orDefault(s.MaxReplay, 2*time.Hour) }

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}
