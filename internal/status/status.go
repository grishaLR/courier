// Package status turns the server's view of its connections and the
// services it relies on into a report people can read: what each one does
// for them, whether it's working, and, when delivery is affected, one
// sentence for the in-app banner.
package status

import (
	"fmt"
	"time"

	"github.com/grishalr/courier-social/internal/svc"
	"github.com/grishalr/courier-social/internal/wsloop"
)

// States, from best to worst.
const (
	OK       = "ok"
	Degraded = "degraded"
	Down     = "down"
)

// rank orders states so the worst can be picked.
var rank = map[string]int{OK: 0, Degraded: 1, Down: 2}

// Component is one connection or service.
type Component struct {
	ID     string    `json:"id"`
	Name   string    `json:"name"`
	Role   string    `json:"role"` // what it does for you
	State  string    `json:"state"`
	Detail string    `json:"detail,omitempty"`
	Since  time.Time `json:"since,omitzero"` // when the current problem began
}

// Report is what /status returns.
type Report struct {
	// State is the worst state of anything affecting delivery.
	State string `json:"state"`
	// Banner is one sentence for the app to show, empty when delivery is
	// fine. Details missing from notifications don't raise a banner; they
	// show on the status page.
	Banner     string      `json:"banner,omitempty"`
	Since      time.Time   `json:"since,omitzero"`
	Components []Component `json:"components"`
	CheckedAt  time.Time   `json:"checkedAt"`
}

// Inputs is everything the report is built from.
type Inputs struct {
	Now time.Time
	// RedisErr is the result of pinging Redis.
	RedisErr error
	// Spacedust is nil when the server doesn't use it.
	Spacedust *wsloop.Health
	// StandbyCovering: a Jetstream standby is covering a Spacedust outage.
	StandbyCovering bool
	Jetstream       *wsloop.Health
	// Threads is the thread stream; nil when there is none.
	Threads *wsloop.Health
	// ThreadsCovering: Jetstream is covering the thread stream.
	ThreadsCovering bool
	Services        []svc.Health
}

// reconnecting is how long a stream may be down before it counts as an
// outage rather than a reconnect.
const reconnecting = 2 * time.Minute

// Build makes the report.
func Build(in Inputs) Report {
	r := Report{State: OK, CheckedAt: in.Now}
	var banners []banner

	add := func(c Component, affectsDelivery bool, message string) {
		r.Components = append(r.Components, c)
		if !affectsDelivery || c.State == OK {
			return
		}
		banners = append(banners, banner{state: c.State, since: c.Since, message: message})
	}

	redis := Component{ID: "redis", Name: "Courier's database",
		Role: "Keeps your settings, your inbox and what's already been delivered.", State: OK}
	if in.RedisErr != nil {
		redis.State, redis.Detail = Down, "Not answering."
	}
	add(redis, true, "Courier is having trouble right now. Notifications may be delayed.")

	// States of the two streams, for the both-down banner.
	spacedustState, jetstreamState := OK, OK
	if h := in.Spacedust; h != nil {
		c := Component{ID: "spacedust", Name: "Spacedust (microcosm)",
			Role: "Tells Courier the moment someone likes, replies to, reposts, quotes, mentions or follows you on Bluesky.", State: OK}
		msg := ""
		if !h.Connected {
			c.Since = h.DownSince
			switch {
			case in.StandbyCovering:
				c.State = Degraded
				c.Detail = fmt.Sprintf("Unreachable since %s. A backup connection to Jetstream is covering for it, so nothing is lost.", clock(h.DownSince))
				msg = "Bluesky notifications are coming through a backup connection and may be a little late."
			case in.Now.Sub(h.DownSince) < reconnecting:
				c.State = Degraded
				c.Detail = "Reconnecting. Anything missed is replayed when it's back."
			default:
				c.State = Down
				c.Detail = fmt.Sprintf("Unreachable since %s.", clock(h.DownSince))
				msg = "Bluesky notifications are delayed. They'll arrive once Courier reconnects."
			}
		}
		spacedustState = c.State
		add(c, true, msg)
	}
	if h := in.Jetstream; h != nil {
		c := Component{ID: "jetstream", Name: "Jetstream",
			Role: "Carries activity from other apps (Tangled, Leaflet, events and more), new posts from blogs you follow, and your blocks. Also stands in for Spacedust when it's down.", State: OK}
		msg := ""
		if !h.Connected {
			c.Since = h.DownSince
			if in.Now.Sub(h.DownSince) < reconnecting {
				c.State = Degraded
				c.Detail = "Reconnecting. It picks up where it left off, so nothing is lost."
			} else {
				c.State = Down
				c.Detail = fmt.Sprintf("All Jetstream instances unreachable since %s. Courier keeps trying, and picks up where it left off.", clock(h.DownSince))
				msg = "Notifications from apps other than Bluesky are delayed. They'll arrive once Courier reconnects."
			}
		}
		jetstreamState = c.State
		add(c, true, msg)
	}

	if h := in.Threads; h != nil {
		c := Component{ID: "spacedust-threads", Name: "Spacedust, threads you follow",
			Role: "Tells Courier about replies further down the threads you follow.", State: OK}
		msg := ""
		if !h.Connected {
			c.Since = h.DownSince
			switch {
			case in.ThreadsCovering:
				c.State = Degraded
				c.Detail = fmt.Sprintf("Unreachable since %s. A backup connection to Jetstream is covering for it.", clock(h.DownSince))
			case in.Now.Sub(h.DownSince) < reconnecting:
				c.State = Degraded
				c.Detail = "Reconnecting."
			default:
				c.State = Down
				c.Detail = fmt.Sprintf("Unreachable since %s.", clock(h.DownSince))
				msg = "Replies in threads you follow are delayed."
			}
		}
		add(c, true, msg)
	}

	for _, h := range in.Services {
		info, known := services[h.Name]
		if !known {
			continue
		}
		c := Component{ID: h.Name, Name: info.name, Role: info.role, State: OK}
		switch {
		case h.Hosts > 0 && h.OpenHosts > 0:
			// One PDS being down is normal on an open network: say so,
			// without calling Courier degraded.
			c.Detail = fmt.Sprintf("%d of the %d servers Courier has read from since it started aren't answering; posts on those show without previews for now.", h.OpenHosts, h.Hosts)
		case h.Open:
			c.State = Degraded
			c.Since = h.Since
			c.Detail = info.whenDown
		}
		add(c, false, "")
	}

	// The worst problem picks the banner; the earliest sets since.
	var worst *banner
	for i := range banners {
		b := &banners[i]
		if rank[b.state] > rank[r.State] {
			r.State = b.state
		}
		if b.message != "" && (worst == nil || rank[b.state] > rank[worst.state]) {
			worst = b
		}
		if !b.since.IsZero() && (r.Since.IsZero() || b.since.Before(r.Since)) {
			r.Since = b.since
		}
	}
	if worst != nil {
		r.Banner = worst.message
	}
	// Both streams down (past reconnecting, with no standby covering)
	// outranks either one alone.
	if spacedustState == Down && jetstreamState == Down && redis.State == OK {
		r.Banner = "Courier can't reach the network right now. Notifications are delayed and will catch up when it's back."
	}
	return r
}

type banner struct {
	state   string
	since   time.Time
	message string
}

// services describes the outside services svc tracks.
var services = map[string]struct{ name, role, whenDown string }{
	svc.AppView: {"Bluesky API",
		"Names, avatars and spam labels for the people in your notifications.",
		"Not answering. Notifications still arrive, with handles instead of names and without spam checks."},
	svc.PLC: {"PLC directory",
		"Finds which server holds someone's posts, so a notification can show what it's about.",
		"Not answering. Notifications still arrive; some show without the post they're about."},
	svc.PDS: {"Personal data servers",
		"Where people's posts live; Courier reads them for previews.", ""},
	svc.DIDWeb: {"did:web hosts",
		"Identity documents for accounts that host their own.", ""},
	svc.Constellation: {"Constellation (microcosm)",
		"Counts and backlinks: how many others liked a post, who's in a thread.",
		"Not answering. Notifications still arrive, without counts."},
	svc.Slingshot: {"Slingshot (microcosm)",
		"A fast cache of posts and identities, so previews load quickly.",
		"Not answering. Courier reads posts from their servers instead; previews may be slower."},
}

// clock formats a time for a sentence, in UTC.
func clock(t time.Time) string { return t.UTC().Format("15:04 MST") }
