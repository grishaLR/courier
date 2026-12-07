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

func TestReconnectsWhenServerStopsAnsweringPings(t *testing.T) {
	// The server never reads, so it never answers pings, and never closes.
	s := newServer(t, func(c *websocket.Conn) { time.Sleep(5 * time.Second) })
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
