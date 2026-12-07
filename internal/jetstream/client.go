package jetstream

import (
	"context"
	"encoding/json"
	"log"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/grishalr/courier-social/internal/wsloop"
)

// cursorRewind is how far before the last seen event a reconnect resumes.
// Instances stamp events with their own receive time, so after switching
// instance a small overlap avoids a gap; duplicates are deduplicated later.
const cursorRewind = 2 * time.Second

type Client struct {
	dids        map[string]bool
	mu          sync.RWMutex
	cursor      int64
	onEvent     func(*Event)
	onCursor    func(int64)
	collections []string
	idleTimeout time.Duration
	loop        *wsloop.Loop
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
	}
	for _, opt := range opts {
		opt(c)
	}
	c.loop = wsloop.New(wsloop.Config{
		Name:        "jetstream",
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
		q.Set("cursor", strconv.FormatInt(c.cursor-cursorRewind.Microseconds(), 10))
	}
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
		log.Printf("jetstream: unmarshal error: %v", err)
		return
	}
	if event.TimeUS > 0 {
		c.cursor = event.TimeUS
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
