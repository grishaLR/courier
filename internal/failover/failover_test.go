package failover

import (
	"testing"
	"time"

	"github.com/grishalr/courier-social/internal/wsloop"
)

type harness struct {
	now     time.Time
	health  wsloop.Health
	starts  []time.Time
	stopped int
	pos     time.Time // how far the standby's replay has got
	s       *Supervisor
}

func newHarness() *harness {
	h := &harness{now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	h.s = &Supervisor{
		Name:    "test",
		Primary: func() wsloop.Health { return h.health },
		Start: func(since time.Time) (func(), func() time.Time) {
			h.starts = append(h.starts, since)
			return func() { h.stopped++ }, func() time.Time { return h.pos }
		},
		Now: func() time.Time { return h.now },
	}
	return h
}

func (h *harness) up(since time.Time) {
	h.health = wsloop.Health{Connected: true, ConnectedSince: since}
}
func (h *harness) down(since time.Time) { h.health = wsloop.Health{DownSince: since} }

func TestStartsAfterDownAfterAndReplaysFromDrop(t *testing.T) {
	h := newHarness()
	drop := h.now
	h.down(drop)

	h.now = drop.Add(90 * time.Second)
	h.s.Tick()
	if len(h.starts) != 0 {
		t.Fatal("started before DownAfter")
	}

	h.now = drop.Add(2 * time.Minute)
	h.s.Tick()
	if want := drop.Add(-time.Minute); len(h.starts) != 1 || !h.starts[0].Equal(want) {
		t.Fatalf("starts = %v, want one from %v (a minute before the drop)", h.starts, want)
	}

	// Further ticks while down don't start it again.
	h.now = h.now.Add(time.Minute)
	h.s.Tick()
	if len(h.starts) != 1 {
		t.Fatalf("started %d times", len(h.starts))
	}
}

func TestReplayIsCapped(t *testing.T) {
	h := newHarness()
	h.down(h.now.Add(-10 * time.Hour))
	h.s.Tick()
	if want := h.now.Add(-2 * time.Hour); len(h.starts) != 1 || !h.starts[0].Equal(want) {
		t.Fatalf("starts = %v, want one from %v", h.starts, want)
	}
}

func TestStopsOnlyAfterPrimaryIsBackForUpAfter(t *testing.T) {
	h := newHarness()
	h.down(h.now.Add(-5 * time.Minute))
	h.s.Tick()

	back := h.now
	h.up(back)
	h.pos = back.Add(time.Hour) // caught up; tested separately
	h.now = back.Add(time.Minute)
	h.s.Tick()
	if h.stopped != 0 {
		t.Fatal("stopped before UpAfter")
	}

	h.now = back.Add(2 * time.Minute)
	h.s.Tick()
	if h.stopped != 1 {
		t.Fatalf("stopped %d times, want 1", h.stopped)
	}
}

// The primary resumes from its reconnect, so the standby must not stop
// until its replay has passed that point, however long that takes.
func TestStandbyRunsUntilReplayCatchesUp(t *testing.T) {
	h := newHarness()
	h.down(h.now.Add(-2 * time.Hour))
	h.s.Tick()

	back := h.now
	h.up(back)
	h.pos = back.Add(-90 * time.Minute) // still replaying the outage
	h.now = back.Add(10 * time.Minute)
	h.s.Tick()
	if h.stopped != 0 {
		t.Fatal("stopped while the replay was behind")
	}

	h.pos = back.Add(10 * time.Second) // past the reconnect, not by the margin
	h.s.Tick()
	if h.stopped != 0 {
		t.Fatal("stopped before the replay passed the reconnect by the margin")
	}

	h.pos = back.Add(31 * time.Second)
	h.s.Tick()
	if h.stopped != 1 {
		t.Fatalf("stopped %d times, want 1 once caught up", h.stopped)
	}
}

func TestFlappingPrimaryKeepsStandby(t *testing.T) {
	h := newHarness()
	h.down(h.now.Add(-5 * time.Minute))
	h.s.Tick()

	// Back for 30s, down again, back again: never long enough to stop.
	for range 4 {
		h.up(h.now)
		h.now = h.now.Add(30 * time.Second)
		h.s.Tick()
		h.down(h.now)
		h.now = h.now.Add(30 * time.Second)
		h.s.Tick()
	}
	if h.stopped != 0 || len(h.starts) != 1 {
		t.Fatalf("starts=%d stops=%d, want 1 and 0", len(h.starts), h.stopped)
	}
}

func TestHealthyPrimaryNeverStartsStandby(t *testing.T) {
	h := newHarness()
	h.up(h.now.Add(-time.Hour))
	for range 10 {
		h.now = h.now.Add(time.Minute)
		h.s.Tick()
	}
	if len(h.starts) != 0 {
		t.Fatal("standby started while primary was up")
	}
}

func TestRunStopsStandbyWhenDone(t *testing.T) {
	h := newHarness()
	h.down(h.now.Add(-5 * time.Minute))
	h.s.Tick()
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() { h.s.Run(time.Hour, done); close(finished) }()
	close(done)
	<-finished
	if h.stopped != 1 {
		t.Fatalf("stopped %d times, want 1", h.stopped)
	}
}
