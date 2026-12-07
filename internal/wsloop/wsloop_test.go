package wsloop

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// server is a test WebSocket server. Each connection is handled by
// behave, which owns the connection until it returns.
type server struct {
	*httptest.Server
	conns atomic.Int32
}

func newServer(t *testing.T, behave func(*websocket.Conn)) *server {
	t.Helper()
	s := &server{}
	up := websocket.Upgrader{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		s.conns.Add(1)
		defer c.Close()
		behave(c)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *server) wsURL() string { return "ws" + strings.TrimPrefix(s.URL, "http") }

// readAll keeps reading so the server answers pings, until the client goes.
func readAll(c *websocket.Conn) {
	for {
		if _, _, err := c.ReadMessage(); err != nil {
			return
		}
	}
}

func fast(urls ...string) Config {
	return Config{
		Name:         "test",
		URLs:         urls,
		BuildURL:     func(b string) string { return b },
		OnMessage:    func([]byte) {},
		PingInterval: 50 * time.Millisecond,
		ReadTimeout:  200 * time.Millisecond,
		MinBackoff:   10 * time.Millisecond,
		MaxBackoff:   20 * time.Millisecond,

		ReconnectDelay: 10 * time.Millisecond,
	}
}

func run(t *testing.T, l *Loop) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// hang returns a handler that never reads (so never answers pings) and
// never closes, until the test ends.
func hang(t *testing.T) func(*websocket.Conn) {
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	return func(*websocket.Conn) { <-stop }
}

func TestReconnectsWhenServerStopsAnsweringPings(t *testing.T) {
	s := newServer(t, hang(t))
	l := New(fast(s.wsURL()))
	run(t, l)
	waitFor(t, "a second connection after the stall", func() bool { return s.conns.Load() >= 2 })
}

func TestQuietButAliveConnectionStays(t *testing.T) {
	// Answers pings but sends nothing: normal for a filtered subscription.
	s := newServer(t, readAll)
	l := New(fast(s.wsURL()))
	run(t, l)
	waitFor(t, "connected", func() bool { return l.Health().Connected })
	time.Sleep(600 * time.Millisecond) // three read timeouts
	if n := s.conns.Load(); n != 1 {
		t.Fatalf("got %d connections, want 1", n)
	}
}

func TestIdleTimeoutReconnects(t *testing.T) {
	s := newServer(t, readAll)
	cfg := fast(s.wsURL())
	cfg.IdleTimeout = 150 * time.Millisecond
	l := New(cfg)
	run(t, l)
	waitFor(t, "a reconnect after going idle", func() bool { return s.conns.Load() >= 2 })
}

func TestDeliversMessages(t *testing.T) {
	s := newServer(t, func(c *websocket.Conn) {
		c.WriteMessage(websocket.TextMessage, []byte("hello"))
		readAll(c)
	})
	got := make(chan string, 1)
	cfg := fast(s.wsURL())
	cfg.OnMessage = func(m []byte) { got <- string(m) }
	l := New(cfg)
	run(t, l)
	select {
	case m := <-got:
		if m != "hello" {
			t.Fatalf("got %q", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no message")
	}
	waitFor(t, "LastMessage set", func() bool { return !l.Health().LastMessage.IsZero() })
}

func TestLastMessageZeroUntilData(t *testing.T) {
	s := newServer(t, readAll)
	l := New(fast(s.wsURL()))
	run(t, l)
	waitFor(t, "connected", func() bool { return l.Health().Connected })
	if lm := l.Health().LastMessage; !lm.IsZero() {
		t.Fatalf("LastMessage = %v before any data", lm)
	}
}

// A stuck instance that still answers pings is left for the next URL, even
// when each stuck session outlasts HealthyAfter (as in production, where
// the idle timeout is 5m and HealthyAfter 1m).
func TestStuckInstanceFailsOver(t *testing.T) {
	stuck := newServer(t, readAll)
	good := newServer(t, func(c *websocket.Conn) {
		go func() {
			for {
				if c.WriteMessage(websocket.TextMessage, []byte("x")) != nil {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		readAll(c)
	})
	cfg := fast(stuck.wsURL(), good.wsURL())
	cfg.IdleTimeout = 150 * time.Millisecond
	cfg.HealthyAfter = 50 * time.Millisecond
	l := New(cfg)
	run(t, l)
	waitFor(t, "moved to the good URL", func() bool { return good.conns.Load() >= 1 })
}

// A handler slower than ReadTimeout must not look like a stalled
// connection while the server keeps sending.
func TestSlowHandlerIsNotAStall(t *testing.T) {
	s := newServer(t, func(c *websocket.Conn) {
		go func() {
			for {
				if c.WriteMessage(websocket.TextMessage, []byte("x")) != nil {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
		}()
		readAll(c)
	})
	cfg := fast(s.wsURL())
	var calls atomic.Int32
	cfg.OnMessage = func([]byte) {
		if calls.Add(1) == 1 {
			time.Sleep(300 * time.Millisecond) // longer than ReadTimeout (200ms)
		}
	}
	l := New(cfg)
	run(t, l)
	waitFor(t, "messages after the slow one", func() bool { return calls.Load() >= 5 })
	if n := s.conns.Load(); n != 1 {
		t.Fatalf("got %d connections, want 1", n)
	}
}

// A handler blocked for longer than IdleTimeout (a full queue) must not
// count as an idle stream.
func TestBlockedHandlerIsNotIdle(t *testing.T) {
	s := newServer(t, func(c *websocket.Conn) {
		go func() {
			for {
				if c.WriteMessage(websocket.TextMessage, []byte("x")) != nil {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		readAll(c)
	})
	cfg := fast(s.wsURL())
	cfg.IdleTimeout = 150 * time.Millisecond
	var calls atomic.Int32
	cfg.OnMessage = func([]byte) {
		if calls.Add(1) == 1 {
			time.Sleep(500 * time.Millisecond)
		}
	}
	l := New(cfg)
	run(t, l)
	waitFor(t, "messages after the blocked one", func() bool { return calls.Load() >= 5 })
	if n := s.conns.Load(); n != 1 {
		t.Fatalf("got %d connections, want 1", n)
	}
}

func TestMovesToNextURLWhenOneKeepsFailing(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "ws://" + ln.Addr().String()
	ln.Close() // nothing listens here now

	s := newServer(t, readAll)
	l := New(fast(dead, s.wsURL()))
	run(t, l)
	waitFor(t, "connected to the second URL", func() bool {
		h := l.Health()
		return h.Connected && h.URL == s.wsURL()
	})
}

func TestReconnectSkipsBackoff(t *testing.T) {
	s := newServer(t, readAll)
	cfg := fast(s.wsURL())
	cfg.MinBackoff = 10 * time.Second
	cfg.MaxBackoff = 10 * time.Second
	l := New(cfg)
	run(t, l)
	waitFor(t, "connected", func() bool { return l.Health().Connected })
	l.Reconnect()
	waitFor(t, "an immediate second connection", func() bool { return s.conns.Load() >= 2 })
}

func TestReconnectsCloseTogetherAreGathered(t *testing.T) {
	s := newServer(t, readAll)
	cfg := fast(s.wsURL())
	cfg.ReconnectDelay = 100 * time.Millisecond
	l := New(cfg)
	run(t, l)
	waitFor(t, "connected", func() bool { return l.Health().Connected })
	for range 5 {
		l.Reconnect()
	}
	waitFor(t, "the gathered reconnect", func() bool { return s.conns.Load() >= 2 })
	time.Sleep(300 * time.Millisecond)
	if n := s.conns.Load(); n != 2 {
		t.Fatalf("got %d connections, want 2", n)
	}
}

// A Reconnect while a dial is in progress must not be lost: the connection
// that dial produces was built from stale parameters.
func TestReconnectDuringDialIsKept(t *testing.T) {
	release := make(chan struct{})
	var dials atomic.Int32
	var built atomic.Int32
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if dials.Add(1) == 1 {
			<-release // hold the first handshake open
		}
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		readAll(c)
	}))
	t.Cleanup(srv.Close)

	cfg := fast("ws" + strings.TrimPrefix(srv.URL, "http"))
	cfg.BuildURL = func(b string) string { built.Add(1); return b }
	l := New(cfg)
	run(t, l)
	waitFor(t, "first dial in progress", func() bool { return dials.Load() == 1 })
	l.Reconnect()
	time.Sleep(50 * time.Millisecond) // let the gathered reconnect fire mid-dial
	close(release)
	waitFor(t, "a second dial with a fresh URL", func() bool { return dials.Load() >= 2 && built.Load() >= 2 })
	waitFor(t, "connected", func() bool { return l.Health().Connected })
}

func TestOnGapReportsEachReconnectButNotTheFirst(t *testing.T) {
	s := newServer(t, readAll)
	type gap struct {
		from, to  time.Time
		requested bool
	}
	gaps := make(chan gap, 4)
	cfg := fast(s.wsURL())
	cfg.OnGap = func(from, to time.Time, requested bool) { gaps <- gap{from, to, requested} }
	l := New(cfg)
	run(t, l)
	waitFor(t, "connected", func() bool { return l.Health().Connected })
	select {
	case g := <-gaps:
		t.Fatalf("gap reported for the first connection: %v", g)
	case <-time.After(100 * time.Millisecond):
	}
	before := time.Now()
	l.Reconnect()
	select {
	case g := <-gaps:
		// A healthy connection's last frame (a pong) is within a ping
		// interval (50ms here) of the reconnect.
		if !g.requested || !g.to.After(g.from) || before.Sub(g.from) > 300*time.Millisecond {
			t.Fatalf("gap %+v, want a requested gap from shortly before %v", g, before)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no gap reported after a reconnect")
	}
}

// A requested reconnect on a connection that had silently stalled starts its
// gap at the last frame it received, not at the reconnect.
func TestRequestedGapStartsAtLastFrame(t *testing.T) {
	var n atomic.Int32
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	s := newServer(t, func(c *websocket.Conn) {
		if n.Add(1) == 1 {
			<-stop // never reads, so never pongs: stalled
			return
		}
		readAll(c)
	})
	type gap struct {
		from, to  time.Time
		requested bool
	}
	gaps := make(chan gap, 4)
	cfg := fast(s.wsURL())
	cfg.ReadTimeout = 5 * time.Second // the stall isn't noticed by itself
	cfg.OnGap = func(from, to time.Time, requested bool) { gaps <- gap{from, to, requested} }
	l := New(cfg)
	run(t, l)
	waitFor(t, "connected", func() bool { return l.Health().Connected })
	connected := l.Health().ConnectedSince
	time.Sleep(300 * time.Millisecond) // stalled for a while
	asked := time.Now()
	l.Reconnect()
	select {
	case g := <-gaps:
		if !g.requested || g.from.After(connected.Add(100*time.Millisecond)) {
			t.Fatalf("gap %+v: want requested, from the last frame (about %v), not the reconnect at %v", g, connected, asked)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no gap reported")
	}
}

// A connection that fails (here: the server stops answering pings) reports
// its gap as not requested.
func TestOnGapAfterFailureIsNotRequested(t *testing.T) {
	var n atomic.Int32
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	s := newServer(t, func(c *websocket.Conn) {
		if n.Add(1) == 1 {
			<-stop // never reads: the client's read times out
			return
		}
		readAll(c)
	})
	gaps := make(chan bool, 4)
	cfg := fast(s.wsURL())
	cfg.OnGap = func(_, _ time.Time, requested bool) { gaps <- requested }
	l := New(cfg)
	run(t, l)
	select {
	case requested := <-gaps:
		if requested {
			t.Fatal("gap after a stall reported as requested")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no gap reported")
	}
}

func TestHealthWhileDown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "ws://" + ln.Addr().String()
	ln.Close()

	l := New(fast(dead))
	run(t, l)
	waitFor(t, "failures recorded", func() bool { return l.Health().Failures >= 2 })
	h := l.Health()
	if h.Connected || h.DownSince.IsZero() || h.LastError == "" {
		t.Fatalf("unexpected health while down: %+v", h)
	}
}

func TestBackoff(t *testing.T) {
	min, max := time.Second, time.Minute
	for failures, want := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 4: 8 * time.Second, 7: time.Minute, 50: time.Minute} {
		for range 20 {
			got := Backoff(failures, min, max)
			if got < want/2 || got > want {
				t.Fatalf("Backoff(%d) = %s, want within [%s, %s]", failures, got, want/2, want)
			}
		}
	}
}
