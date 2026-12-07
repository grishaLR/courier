package jetstream

import (
	"context"
	"encoding/json"
	"log"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/grishalr/courier-social/internal/wsloop"
)

// How far before the last seen event a reconnect resumes. Each instance
// stamps events with its own receive time, and an instance being left is
// often running behind, so switching instance rewinds further. Replays are
// safe: blocks and subscriptions are idempotent, and blog posts are
// deduplicated for 60s, longer than either rewind.
const (
	rewindSameURL   = 2 * time.Second
	rewindSwitchURL = 30 * time.Second
)

type Client struct {
	dids        map[string]bool
	mu          sync.RWMutex
	cursor      int64
	onEvent     func(*Event)
	onCursor    func(int64)
	collections []string
	idleTimeout time.Duration
	name        string
	position    atomic.Int64 // time_us of the latest event handled
	loop        *wsloop.Loop

	// lastBase is the instance of the previous connection. lowerOK lets
	// the first event after switching instance move the cursor back, since
	// the new instance's clock differs; otherwise the cursor only advances.
	lastBase string
	lowerOK  bool
}

type Option func(*Client)

func WithCollections(cols []string) Option {
	return func(c *Client) {
		c.collections = cols
	}
}

func WithCursor(cursor int64) Option {
	return func(c *Client) {
		c.cursor = cursor
	}
}

func WithOnCursor(fn func(int64)) Option {
	return func(c *Client) {
		c.onCursor = fn
	}
}

// Position is the time of the latest event handled, by the instance's clock;
// zero before the first. Safe to call from any goroutine.
func (c *Client) Position() time.Time {
	us := c.position.Load()
	if us == 0 {
		return time.Time{}
	}
	return time.UnixMicro(us)
}

// WithName sets the name used in logs. Default "jetstream".
func WithName(name string) Option {
	return func(c *Client) {
		c.name = name
	}
}

// WithIdleTimeout reconnects when no event has arrived for d, even though
// the connection still answers pings. Use it only for subscriptions that are
// never quiet for that long.
func WithIdleTimeout(d time.Duration) Option {
	return func(c *Client) {
		c.idleTimeout = d
	}
}

// NewClient subscribes to the first of urls that works, moving to the next
// when one keeps failing.
func NewClient(urls []string, dids []string, onEvent func(*Event), opts ...Option) *Client {
	didSet := make(map[string]bool, len(dids))
	for _, d := range dids {
		didSet[d] = true
	}
	c := &Client{
		dids:    didSet,
		onEvent: onEvent,
		name:    "jetstream",
	}
	for _, opt := range opts {
		opt(c)
	}
	c.loop = wsloop.New(wsloop.Config{
		Name:        c.name,
		URLs:        urls,
		BuildURL:    c.buildURL,
		OnMessage:   c.handle,
		IdleTimeout: c.idleTimeout,
	})
	return c
}

// buildURL and handle both run on the Run goroutine, so cursor needs no lock.
func (c *Client) buildURL(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	q := u.Query()
	// No wantedDIDs — filter by collection type server-side, match DIDs in-process.
	for _, col := range c.collections {
		q.Add("wantedCollections", col)
	}
	if c.cursor > 0 {
		rewind := rewindSameURL
		if c.lastBase != "" && base != c.lastBase {
			rewind = rewindSwitchURL
			c.lowerOK = true
		}
		q.Set("cursor", strconv.FormatInt(c.cursor-rewind.Microseconds(), 10))
	}
	c.lastBase = base
	u.RawQuery = q.Encode()
	return u.String()
}

// Run keeps the subscription alive until ctx is done.
func (c *Client) Run(ctx context.Context) error {
	return c.loop.Run(ctx)
}

func (c *Client) handle(msg []byte) {
	var event Event
	if err := json.Unmarshal(msg, &event); err != nil {
		log.Printf("%s: unmarshal error: %v", c.name, err)
		return
	}
	// Replayed events after a reconnect are older than the cursor; keep
	// the cursor where it was so it doesn't creep back on every reconnect.
	if event.TimeUS > c.position.Load() {
		c.position.Store(event.TimeUS)
	}
	if event.TimeUS > c.cursor || (event.TimeUS > 0 && c.lowerOK) {
		c.cursor = event.TimeUS
		c.lowerOK = false
		if c.onCursor != nil {
			c.onCursor(event.TimeUS)
		}
	}
	c.onEvent(&event)
}

// Health reports the connection state.
func (c *Client) Health() wsloop.Health {
	return c.loop.Health()
}

// AddDID adds a DID to the watched set. In this initial version,
// it requires a reconnect. Future: send options update message.
func (c *Client) AddDID(did string) {
	c.mu.Lock()
	c.dids[did] = true
	c.mu.Unlock()
}

// RemoveDID removes a DID from the watched set.
func (c *Client) RemoveDID(did string) {
	c.mu.Lock()
	delete(c.dids, did)
	c.mu.Unlock()
}

// Reconnect reconnects at once with the current DID set.
func (c *Client) Reconnect() {
	c.loop.Reconnect()
}
