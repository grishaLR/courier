// Package failover starts a standby subscription while a primary one is
// down, and stops it once the primary has been back for a while.
//
// Courier uses it to cover Spacedust with Jetstream: when Spacedust has been
// down for DownAfter, a Jetstream subscription to the same collections starts
// from shortly before Spacedust dropped (Jetstream can replay), so the outage
// leaves no gap. Events seen twice are deduplicated by the caller.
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
	// Start starts the standby, replaying from since, and returns a
	// function that stops it.
	Start func(since time.Time) (stop func())
	// DownAfter is how long the primary must be down before the standby
	// starts. Default 2m.
	DownAfter time.Duration
	// UpAfter is how long the primary must be back before the standby
	// stops. Default 2m.
	UpAfter time.Duration
	// Lead starts the replay this long before the primary was marked down,
	// since a stalled connection is only noticed after its read timeout.
	// Default 1m.
	Lead time.Duration
	// MaxReplay caps how far back the standby starts. Default 2h.
	MaxReplay time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu      sync.Mutex
	stop    func()
	started time.Time
}

// Active reports whether the standby is running, and since when.
func (s *Supervisor) Active() (bool, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stop != nil, s.started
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

	switch {
	case s.stop == nil && !h.Connected && !h.DownSince.IsZero() && now.Sub(h.DownSince) >= s.downAfter():
		since := h.DownSince.Add(-s.lead())
		if oldest := now.Add(-s.maxReplay()); since.Before(oldest) {
			since = oldest
		}
		log.Printf("failover: %s down since %s; starting standby from %s",
			s.Name, h.DownSince.UTC().Format(time.RFC3339), since.UTC().Format(time.RFC3339))
		s.stop = s.Start(since)
		s.started = now

	case s.stop != nil && h.Connected && now.Sub(h.ConnectedSince) >= s.upAfter():
		log.Printf("failover: %s back since %s; stopping standby",
			s.Name, h.ConnectedSince.UTC().Format(time.RFC3339))
		s.stop()
		s.stop = nil
		s.started = time.Time{}
	}
}

func (s *Supervisor) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Supervisor) downAfter() time.Duration { return orDefault(s.DownAfter, 2*time.Minute) }
func (s *Supervisor) upAfter() time.Duration   { return orDefault(s.UpAfter, 2*time.Minute) }
func (s *Supervisor) lead() time.Duration      { return orDefault(s.Lead, time.Minute) }
func (s *Supervisor) maxReplay() time.Duration { return orDefault(s.MaxReplay, 2*time.Hour) }

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}
