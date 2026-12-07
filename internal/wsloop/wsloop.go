// Package wsloop keeps a WebSocket subscription alive: it notices a
// connection that has gone quiet without closing, backs off between failed
// attempts, and moves on to the next URL when one keeps failing.
package wsloop

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// Config describes one subscription.
type Config struct {
	// Name prefixes log lines, e.g. "spacedust".
	Name string
	// URLs are the base endpoints, tried in order. Must not be empty.
	URLs []string
	// BuildURL turns a base endpoint into the URL to dial, adding query
	// parameters. It is called before every attempt, so it can read state
	// that changes between connections (a cursor, the watched DIDs).
	BuildURL func(base string) string
	// OnMessage receives every data message, on the reading goroutine.
	OnMessage func(msg []byte)

	// PingInterval is how often a ping is sent. Default 20s.
	PingInterval time.Duration
	// ReadTimeout is how long the connection may go without any frame
	// (data, ping or pong) before it is treated as stalled. Default 45s.
	ReadTimeout time.Duration
	// IdleTimeout, if set, reconnects when no data message has arrived for
	// this long even though pings still work. Only for streams that are
	// never legitimately quiet.
	IdleTimeout time.Duration
	// MinBackoff and MaxBackoff bound the wait between failed attempts.
	// Defaults 1s and 60s.
	MinBackoff, MaxBackoff time.Duration
	// HealthyAfter is how long a connection must last for the next failure
	// to start the backoff over. Default 1m.
	HealthyAfter time.Duration
	// FailuresPerURL is how many failures in a row move to the next URL.
	// Default 2.
	FailuresPerURL int
}

// Health is a snapshot of the subscription's state.
type Health struct {
	Connected      bool
	URL            string    // base URL in use or being tried
	ConnectedSince time.Time // zero unless connected
	DownSince      time.Time // zero while connected
	LastMessage    time.Time
	LastError      string
	Failures       int // failed attempts in a row
}

// Loop runs one subscription. Create it with New and start it with Run.
type Loop struct {
	cfg Config

	mu        sync.Mutex
	conn      *websocket.Conn
	urlIdx    int
	health    Health
	requested bool // Reconnect was called; skip the backoff once

	lastMessage atomic.Int64 // unix nanos
}

// New fills in defaults. It panics if cfg has no URLs, no BuildURL or no
// OnMessage, since that is a programming error.
func New(cfg Config) *Loop {
	if len(cfg.URLs) == 0 || cfg.BuildURL == nil || cfg.OnMessage == nil {
		panic("wsloop: Config needs URLs, BuildURL and OnMessage")
	}
	if cfg.PingInterval <= 0 {
		cfg.PingInterval = 20 * time.Second
	}
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = 45 * time.Second
	}
	if cfg.MinBackoff <= 0 {
		cfg.MinBackoff = time.Second
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = time.Minute
	}
	if cfg.HealthyAfter <= 0 {
		cfg.HealthyAfter = time.Minute
	}
	if cfg.FailuresPerURL <= 0 {
		cfg.FailuresPerURL = 2
	}
	l := &Loop{cfg: cfg}
	l.health.URL = cfg.URLs[0]
	l.health.DownSince = time.Now()
	return l
}

// Run connects and keeps reconnecting until ctx is done.
func (l *Loop) Run(ctx context.Context) error {
	failures := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		base := l.currentURL()
		started := time.Now()
		err := l.session(ctx, base)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		l.mu.Lock()
		requested := l.requested
		l.requested = false
		l.mu.Unlock()

		if requested {
			// Asked to reconnect (e.g. the watched DIDs changed): no backoff.
			l.markDown(nil, 0)
			failures = 0
			continue
		}
		if time.Since(started) >= l.cfg.HealthyAfter {
			failures = 0
		}
		failures++
		if len(l.cfg.URLs) > 1 && failures%l.cfg.FailuresPerURL == 0 {
			l.nextURL()
		}
		l.markDown(err, failures)

		wait := Backoff(failures, l.cfg.MinBackoff, l.cfg.MaxBackoff)
		log.Printf("%s: disconnected (%v); retrying %s in %s", l.cfg.Name, err, l.currentURL(), wait.Round(time.Millisecond))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// Reconnect drops the current connection so the next one is built with
// fresh parameters. The reconnect happens at once, without backoff.
func (l *Loop) Reconnect() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn != nil {
		l.requested = true
		l.conn.Close()
	}
}

// Health returns a snapshot of the subscription's state.
func (l *Loop) Health() Health {
	l.mu.Lock()
	h := l.health
	l.mu.Unlock()
	if ns := l.lastMessage.Load(); ns != 0 {
		h.LastMessage = time.Unix(0, ns)
	}
	return h
}

var errIdle = errors.New("no data")

func (l *Loop) session(ctx context.Context, base string) error {
	dialer := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: 15 * time.Second,
	}
	conn, resp, err := dialer.DialContext(ctx, l.cfg.BuildURL(base), nil)
	if err != nil {
		if resp != nil {
			return fmt.Errorf("dial: %w (HTTP %d)", err, resp.StatusCode)
		}
		return fmt.Errorf("dial: %w", err)
	}
	defer conn.Close()

	l.mu.Lock()
	l.conn = conn
	now := time.Now()
	l.health.URL = base
	l.health.Connected = true
	l.health.ConnectedSince = now
	l.health.DownSince = time.Time{}
	l.health.LastError = ""
	l.health.Failures = 0
	l.mu.Unlock()
	l.lastMessage.Store(now.UnixNano())
	defer func() {
		l.mu.Lock()
		l.conn = nil
		l.mu.Unlock()
	}()
	log.Printf("%s: connected to %s", l.cfg.Name, base)

	extend := func() { conn.SetReadDeadline(time.Now().Add(l.cfg.ReadTimeout)) }
	extend()
	conn.SetPongHandler(func(string) error { extend(); return nil })
	conn.SetPingHandler(func(data string) error {
		extend()
		err := conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(5*time.Second))
		if errors.Is(err, websocket.ErrCloseSent) {
			return nil
		}
		return err
	})

	// The watchdog pings, enforces the idle timeout and closes the
	// connection when ctx is done. Closing unblocks ReadMessage below.
	var idle atomic.Bool
	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(l.cfg.PingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				conn.Close()
				return
			case <-ticker.C:
				if l.cfg.IdleTimeout > 0 && time.Since(time.Unix(0, l.lastMessage.Load())) > l.cfg.IdleTimeout {
					idle.Store(true)
					conn.Close()
					return
				}
				if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)); err != nil {
					conn.Close()
					return
				}
			}
		}
	}()

	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			if idle.Load() {
				return fmt.Errorf("%w for %s", errIdle, l.cfg.IdleTimeout)
			}
			return fmt.Errorf("read: %w", err)
		}
		extend()
		l.lastMessage.Store(time.Now().UnixNano())
		l.cfg.OnMessage(msg)
	}
}

func (l *Loop) markDown(err error, failures int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.health.Connected || l.health.DownSince.IsZero() {
		l.health.DownSince = time.Now()
	}
	l.health.Connected = false
	l.health.ConnectedSince = time.Time{}
	l.health.Failures = failures
	if err != nil {
		l.health.LastError = err.Error()
	}
}

func (l *Loop) currentURL() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cfg.URLs[l.urlIdx]
}

func (l *Loop) nextURL() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.urlIdx = (l.urlIdx + 1) % len(l.cfg.URLs)
	l.health.URL = l.cfg.URLs[l.urlIdx]
}

// Backoff is the wait before attempt number failures (1-based): it doubles
// from min up to max, and a random part of up to half spreads reconnects out.
func Backoff(failures int, min, max time.Duration) time.Duration {
	d := min
	for i := 1; i < failures && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	half := d / 2
	return half + rand.N(half+1)
}
