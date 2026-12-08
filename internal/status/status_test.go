package status

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/grishalr/courier-social/internal/svc"
	"github.com/grishalr/courier-social/internal/wsloop"
)

var now = time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)

func up() *wsloop.Health { return &wsloop.Health{Connected: true, ConnectedSince: now.Add(-time.Hour)} }
func downFor(d time.Duration) *wsloop.Health {
	return &wsloop.Health{DownSince: now.Add(-d)}
}

func component(r Report, id string) Component {
	for _, c := range r.Components {
		if c.ID == id {
			return c
		}
	}
	return Component{}
}

func TestAllWell(t *testing.T) {
	r := Build(Inputs{Now: now, Spacedust: up(), Jetstream: up(), Services: []svc.Health{{Name: svc.AppView}}})
	if r.State != OK || r.Banner != "" {
		t.Fatalf("got %s %q", r.State, r.Banner)
	}
	if c := component(r, svc.AppView); c.Role == "" || c.State != OK {
		t.Fatalf("appview %+v", c)
	}
}

// A brief reconnect isn't an outage: no banner.
func TestReconnectRaisesNoBanner(t *testing.T) {
	r := Build(Inputs{Now: now, Spacedust: downFor(30 * time.Second), Jetstream: up()})
	if r.Banner != "" || component(r, "spacedust").State != Degraded {
		t.Fatalf("got %s %q", r.State, r.Banner)
	}
}

func TestSpacedustCoveredByStandby(t *testing.T) {
	r := Build(Inputs{Now: now, Spacedust: downFor(10 * time.Minute), StandbyCovering: true, Jetstream: up()})
	if r.State != Degraded || !strings.Contains(r.Banner, "backup") || !r.Since.Equal(now.Add(-10*time.Minute)) {
		t.Fatalf("got %s %q since %v", r.State, r.Banner, r.Since)
	}
	if !strings.Contains(component(r, "spacedust").Detail, "covering") {
		t.Fatalf("detail %q", component(r, "spacedust").Detail)
	}
}

func TestJetstreamOutage(t *testing.T) {
	r := Build(Inputs{Now: now, Spacedust: up(), Jetstream: downFor(5 * time.Minute)})
	if r.State != Down || !strings.Contains(r.Banner, "other than Bluesky") {
		t.Fatalf("got %s %q", r.State, r.Banner)
	}
}

func TestBothStreamsDown(t *testing.T) {
	r := Build(Inputs{Now: now, Spacedust: downFor(5 * time.Minute), Jetstream: downFor(5 * time.Minute)})
	if r.State != Down || !strings.Contains(r.Banner, "can't reach the network") {
		t.Fatalf("got %s %q", r.State, r.Banner)
	}
}

// Spacedust only reconnecting: the Jetstream banner, not "can't reach the network".
func TestBothDownNeedsSpacedustPastReconnecting(t *testing.T) {
	r := Build(Inputs{Now: now, Spacedust: downFor(30 * time.Second), Jetstream: downFor(5 * time.Minute)})
	if !strings.Contains(r.Banner, "other than Bluesky") {
		t.Fatalf("got %q", r.Banner)
	}
}

func TestRedisDown(t *testing.T) {
	r := Build(Inputs{Now: now, RedisErr: errors.New("refused"), Spacedust: up(), Jetstream: up()})
	if r.State != Down || r.Banner == "" {
		t.Fatalf("got %s %q", r.State, r.Banner)
	}
}

// Missing details (names, previews) show on the status page, not as a banner.
func TestServiceOutageShowsWithoutBanner(t *testing.T) {
	r := Build(Inputs{Now: now, Spacedust: up(), Jetstream: up(), Services: []svc.Health{
		{Name: svc.AppView, Open: true, Since: now.Add(-time.Hour), LastFail: now.Add(-time.Minute)},
		{Name: svc.PDS, Hosts: 12, OpenHosts: 1},
	}})
	if r.State != OK || r.Banner != "" {
		t.Fatalf("got %s %q", r.State, r.Banner)
	}
	if c := component(r, svc.AppView); c.State != Degraded || c.Detail == "" || !c.Since.Equal(now.Add(-time.Hour)) {
		t.Fatalf("appview %+v", c)
	}
	if c := component(r, svc.PDS); c.State != OK || !strings.Contains(c.Detail, "1 of the 12") {
		t.Fatalf("pds %+v", c)
	}
}

// The thread stream down only for long raises its own banner; the
// Jetstream standby covering, or a reconnect, doesn't.
func TestThreadStream(t *testing.T) {
	r := Build(Inputs{Now: now, Spacedust: up(), Jetstream: up(), Threads: downFor(10 * time.Minute)})
	if c := component(r, "spacedust-threads"); c.State != Down || !strings.Contains(r.Banner, "threads you follow") {
		t.Fatalf("down: %+v %q", c, r.Banner)
	}
	r = Build(Inputs{Now: now, Spacedust: downFor(10 * time.Minute), Jetstream: up(), StandbyCovering: true,
		Threads: downFor(10 * time.Minute), ThreadsCovering: true})
	if c := component(r, "spacedust-threads"); c.State != Degraded {
		t.Fatalf("covered: %+v", c)
	}
	r = Build(Inputs{Now: now, Spacedust: up(), Jetstream: up(), Threads: downFor(time.Minute)})
	if r.Banner != "" {
		t.Fatalf("reconnecting: %q", r.Banner)
	}
	if c := component(Build(Inputs{Now: now, Spacedust: up()}), "spacedust-threads"); c.ID != "" {
		t.Fatal("shown without a thread stream")
	}
}
