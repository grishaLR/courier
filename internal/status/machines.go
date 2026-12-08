package status

import (
	"context"
	"encoding/json"
	"time"

	"github.com/grishalr/courier-social/internal/wsloop"
	"github.com/redis/go-redis/v9"
)

// MachineHealth is one machine's view of the streams. Every machine watches
// every user and dedup lets any of them deliver, so /status merges all
// machines' views rather than reporting whichever one answered.
type MachineHealth struct {
	Machine   string         `json:"machine"`
	Spacedust *wsloop.Health `json:"spacedust,omitempty"`
	Jetstream *wsloop.Health `json:"jetstream,omitempty"`
	// Threads is the thread stream: replies in threads people follow.
	Threads *wsloop.Health `json:"threads,omitempty"`
	// ThreadsCovering: the thread stream's Jetstream backup is running.
	ThreadsCovering bool `json:"threadsCovering,omitempty"`
	// Covering: a Jetstream standby is running for a Spacedust outage.
	Covering bool      `json:"covering"`
	At       time.Time `json:"at"`
}

// Merge combines machines' views. A stream is up if it's up on any machine.
// When it's down on all of them, it's been down since the last one lost it.
// The standby covers only where its own Jetstream is connected.
func Merge(ms []MachineHealth) (spacedust, jetstream *wsloop.Health, covering bool) {
	spacedust = merge(ms, func(m MachineHealth) *wsloop.Health { return m.Spacedust })
	jetstream = merge(ms, func(m MachineHealth) *wsloop.Health { return m.Jetstream })
	for _, m := range ms {
		if m.Covering && m.Jetstream != nil && m.Jetstream.Connected {
			covering = true
		}
	}
	return spacedust, jetstream, covering
}

// MergeThreads is the thread stream's state across machines, as Merge,
// and whether a machine's backup is covering it.
func MergeThreads(ms []MachineHealth) (threads *wsloop.Health, covering bool) {
	for _, m := range ms {
		covering = covering || m.ThreadsCovering
	}
	return merge(ms, func(m MachineHealth) *wsloop.Health { return m.Threads }), covering
}

func merge(ms []MachineHealth, get func(MachineHealth) *wsloop.Health) *wsloop.Health {
	var out *wsloop.Health
	for _, m := range ms {
		h := get(m)
		switch {
		case h == nil:
		case h.Connected:
			return h
		case out == nil || h.DownSince.After(out.DownSince):
			out = h
		}
	}
	return out
}

// Board shares machines' health through Redis. Each entry expires, so a
// machine that stopped is left out.
type Board struct {
	rdb *redis.Client
	TTL time.Duration
}

const machinesKey = "status:machines"

func machineKey(id string) string { return "status:machine:" + id }

func NewBoard(rdb *redis.Client) *Board { return &Board{rdb: rdb, TTL: 90 * time.Second} }

// Publish records this machine's view.
func (b *Board) Publish(ctx context.Context, h MachineHealth) error {
	data, err := json.Marshal(h)
	if err != nil {
		return err
	}
	_, err = b.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Set(ctx, machineKey(h.Machine), data, b.TTL)
		p.SAdd(ctx, machinesKey, h.Machine)
		return nil
	})
	return err
}

// All returns every live machine's view; entries that expired are dropped.
func (b *Board) All(ctx context.Context) ([]MachineHealth, error) {
	ids, err := b.rdb.SMembers(ctx, machinesKey).Result()
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = machineKey(id)
	}
	vals, err := b.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	var out []MachineHealth
	for i, v := range vals {
		s, ok := v.(string)
		var h MachineHealth
		if !ok || json.Unmarshal([]byte(s), &h) != nil {
			b.rdb.SRem(ctx, machinesKey, ids[i])
			continue
		}
		out = append(out, h)
	}
	return out, nil
}
