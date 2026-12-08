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
	// parameters. It is called before every attempt, on the Run goroutine,
	// so it can read state that changes between connections (a cursor, the
	// watched DIDs).
	BuildURL func(base string) string
	// OnMessage receives every data message, on the Run goroutine. Time
	// spent here does not count towards ReadTimeout.
	OnMessage func(msg []byte)

	// PingInterval is how often a ping is sent. Default 20s.
	PingInterval time.Duration
	// ReadTimeout is how long a read may wait without any frame (data,
	// ping or pong) before the connection is treated as stalled.
	// Default 45s.
	ReadTimeout time.Duration
	// IdleTimeout, if set, reconnects when no data message has arrived for
	// this long even though pings still work. Only for streams that are
	// never legitimately quiet. Time spent in OnMessage doesn't count, so a
	// handler waiting on a full queue isn't taken for a stuck stream.
	IdleTimeout time.Duration
	// MinBackoff and MaxBackoff bound the wait between failed attempts.
	// Defaults 1s and 60s.
	MinBackoff, MaxBackoff time.Duration
	// HealthyAfter is how long a connection must keep delivering data for
	// the failure count to start over. Default 1m.
	HealthyAfter time.Duration
	// FailuresPerURL is how many failures in a row move to the next URL.
	// Default 2.
	FailuresPerURL int
	// ReconnectDelay gathers Reconnect calls made close together into one
	// reconnect. Default 1.5s.
	ReconnectDelay time.Duration
	// OnGap, if set, is called on every reconnect after the first
	// connection, with when the previous connection was marked down and
	// when this one came up: the stretch this subscription missed.
	// requested is true when the gap was only a Reconnect, so from is
	// exact; otherwise the connection failed, and may have been stalled for
	// up to ReadTimeout before from. It runs on the Run goroutine and must
	// return quickly.
	OnGap func(from, to time.Time, requested bool)
	// OnConnect, if set, runs on every new connection before any message
	// is read, on the Run goroutine: for a subscription that sets its
	// filters with Send rather than in the URL.
	OnConnect func()
}

// ErrNotConnected: Send without a connection. The next connection builds
// its URL (and runs OnConnect) afresh, so a change isn't lost.
var ErrNotConnected = errors.New("wsloop: not connected")

// Health is a snapshot of the subscription's state.
type Health struct {
	Connected      bool
	URL            string    // base URL in use or being tried
	ConnectedSince time.Time // zero unless connected
	DownSince      time.Time // zero while connected
	LastMessage    time.Time // last data message; zero if none yet
	LastError      string
	// Failures counts failed sessions in a row: dials that failed and
	// connections that ended before delivering data for HealthyAfter.
	Failures int
}

// Loop runs one subscription. Create it with New and start it with Run.
type Loop struct {
	cfg Config

	everConnected bool // only touched on the Run goroutine

	mu        sync.Mutex
	conn      *websocket.Conn
	urlIdx    int
	health    Health
	requested bool // a reconnect was asked for since the URL was built
	// downRequested: the current down period has only been Reconnects, no
	// failures.
	downRequested bool
	pending       *time.Timer // a gathered Reconnect waiting to fire
	writeMu       sync.Mutex  // one data write at a time

	lastData atomic.Int64 // unix nanos of the last data message, 0 if none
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
	if cfg.ReconnectDelay <= 0 {
		cfg.ReconnectDelay = 1500 * time.Millisecond
	}
	l := &Loop{cfg: cfg}
	l.health.URL = cfg.URLs[0]
	l.health.DownSince = time.Now()
	return l
}

// outcome is how a session ended.
type outcome struct {
	err       error
	connected bool // the dial succeeded
	healthy   bool // it delivered data for HealthyAfter
	requested bool // it ended because Reconnect asked
	// lastFrame is when the connection last received anything (data,
	// ping or pong): the latest moment it is known to have been working.
	lastFrame time.Time
}

var errIdle = errors.New("no data")

// Run connects and keeps reconnecting until ctx is done.
func (l *Loop) Run(ctx context.Context) error {
	failures := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		out := l.session(ctx, l.currentURL())
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if out.requested {
			// Asked to reconnect (the watched DIDs changed): at once, and
			// without touching the failure count.
			// The drop is exact, but the connection may have stalled
			// unnoticed before it: the gap starts at its last frame.
			l.markDown(nil, failures, out.lastFrame)
			continue
		}
		if out.healthy {
			failures = 0
		}
		failures++
		if len(l.cfg.URLs) > 1 && failures%l.cfg.FailuresPerURL == 0 {
			l.nextURL()
		}
		l.markDown(out.err, failures, time.Time{})

		wait := Backoff(failures, l.cfg.MinBackoff, l.cfg.MaxBackoff)
		log.Printf("%s: disconnected (%v); retrying %s in %s", l.cfg.Name, out.err, l.currentURL(), wait.Round(time.Millisecond))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// Reconnect makes the subscription reconnect so its URL is built again with
// fresh parameters. Calls within ReconnectDelay of each other are gathered
// into one reconnect, which skips the backoff. A call made while a dial is
// in progress takes effect as soon as that dial completes.
func (l *Loop) Reconnect() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pending != nil {
		return
	}
	l.pending = time.AfterFunc(l.cfg.ReconnectDelay, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.pending = nil
		l.requested = true
		if l.conn != nil {
			l.conn.Close()
		}
	})
}

// Send writes a text message on the current connection.
func (l *Loop) Send(msg []byte) error {
	l.mu.Lock()
	conn := l.conn
	l.mu.Unlock()
	if conn == nil {
		return ErrNotConnected
	}
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return conn.WriteMessage(websocket.TextMessage, msg)
}

// Health returns a snapshot of the subscription's state.
func (l *Loop) Health() Health {
	l.mu.Lock()
	h := l.health
	l.mu.Unlock()
	if ns := l.lastData.Load(); ns != 0 {
		h.LastMessage = time.Unix(0, ns)
	}
	return h
}

func (l *Loop) session(ctx context.Context, base string) outcome {
	// Clear the request before building the URL: the URL built now
	// reflects every change asked for so far.
	l.mu.Lock()
	l.requested = false
	l.mu.Unlock()

	dialer := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: 15 * time.Second,
	}
	conn, resp, err := dialer.DialContext(ctx, l.cfg.BuildURL(base), nil)
	if err != nil {
		if resp != nil {
			err = fmt.Errorf("dial: %w (HTTP %d)", err, resp.StatusCode)
		} else {
			err = fmt.Errorf("dial: %w", err)
		}
		return outcome{err: err}
	}
	defer conn.Close()

	connectedAt := time.Now()
	l.mu.Lock()
	if l.requested {
		// Reconnect was asked for during the dial, so this connection was
		// built from stale parameters.
		l.mu.Unlock()
		return outcome{connected: true, requested: true}
	}
	gapFrom := l.health.DownSince
	gapRequested := l.downRequested
	l.conn = conn
	l.health.URL = base
	l.health.Connected = true
	l.health.ConnectedSince = connectedAt
	l.health.DownSince = time.Time{}
	l.health.LastError = ""
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		l.conn = nil
		l.mu.Unlock()
	}()
	log.Printf("%s: connected to %s", l.cfg.Name, base)
	if l.cfg.OnConnect != nil {
		l.cfg.OnConnect()
	}
	if l.everConnected && l.cfg.OnGap != nil && !gapFrom.IsZero() {
		l.cfg.OnGap(gapFrom, connectedAt, gapRequested)
	}
	l.everConnected = true

	var sessionData atomic.Int64 // last data in this session, unix nanos
	sessionData.Store(connectedAt.UnixNano())
	healthy := func() bool {
		return time.Unix(0, sessionData.Load()).Sub(connectedAt) >= l.cfg.HealthyAfter
	}

	extend := func() { conn.SetReadDeadline(time.Now().Add(l.cfg.ReadTimeout)) }
	var lastFrame atomic.Int64 // unix nanos
	lastFrame.Store(connectedAt.UnixNano())
	heard := func() { lastFrame.Store(time.Now().UnixNano()) }
	conn.SetPongHandler(func(string) error { heard(); extend(); return nil })
	conn.SetPingHandler(func(data string) error {
		heard()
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
	var inHandler atomic.Bool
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
				if l.cfg.IdleTimeout > 0 && !inHandler.Load() && time.Since(time.Unix(0, sessionData.Load())) > l.cfg.IdleTimeout {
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
		// Set the deadline just before reading, so a slow OnMessage is
		// not mistaken for a stalled connection.
		extend()
		_, msg, err := conn.ReadMessage()
		if err != nil {
			l.mu.Lock()
			requested := l.requested
			l.mu.Unlock()
			switch {
			case requested:
				return outcome{connected: true, requested: true, healthy: healthy(), lastFrame: time.Unix(0, lastFrame.Load())}
			case idle.Load():
				// Stuck while still answering pings: always a failure, so
				// a stuck instance is left for the next one.
				return outcome{err: fmt.Errorf("%w for %s", errIdle, l.cfg.IdleTimeout), connected: true}
			default:
				return outcome{err: fmt.Errorf("read: %w", err), connected: true, healthy: healthy()}
			}
		}
		now := time.Now().UnixNano()
		sessionData.Store(now)
		lastFrame.Store(now)
		l.lastData.Store(now)
		inHandler.Store(true)
		l.cfg.OnMessage(msg)
		// Idle time counts from when the handler is done.
		sessionData.Store(time.Now().UnixNano())
		inHandler.Store(false)
	}
}

// markDown records a failed or ended session. For a requested reconnect,
// lastFrame (if set) moves the start of the down period back to when the
// old connection last heard anything.
func (l *Loop) markDown(err error, failures int, lastFrame time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.health.Connected || l.health.DownSince.IsZero() {
		l.health.DownSince = time.Now()
		if err == nil && !lastFrame.IsZero() && lastFrame.Before(l.health.DownSince) {
			l.health.DownSince = lastFrame
		}
		l.downRequested = err == nil
	} else if err != nil {
		l.downRequested = false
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
