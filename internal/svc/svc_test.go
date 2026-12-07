package svc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// server answers with status (and body) set by the test, counting calls.
type server struct {
	*httptest.Server
	status atomic.Int32
	calls  atomic.Int32
	ua     atomic.Value
	delay  atomic.Int64
	body   atomic.Value
}

func newServer(t *testing.T) *server {
	s := &server{}
	s.status.Store(200)
	s.body.Store(`{"ok":true}`)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.calls.Add(1)
		s.ua.Store(r.Header.Get("User-Agent"))
		if d := time.Duration(s.delay.Load()); d > 0 {
			select {
			case <-time.After(d):
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(int(s.status.Load()))
		w.Write([]byte(s.body.Load().(string)))
	}))
	t.Cleanup(s.Close)
	return s
}

func newClient(s *server, clk *clock) *Client {
	return New(Config{HTTP: s.Client(), Now: clk.Now, Timeout: 200 * time.Millisecond, MinCooldown: 10 * time.Second, MaxCooldown: 40 * time.Second})
}

func TestGetSendsUserAgentAndReturnsBody(t *testing.T) {
	s := newServer(t)
	c := newClient(s, &clock{now: time.Unix(0, 0)})
	var out struct{ OK bool }
	if err := c.GetJSON(context.Background(), AppView, s.URL, &out); err != nil || !out.OK {
		t.Fatalf("got %+v, %v", out, err)
	}
	if ua := s.ua.Load(); ua != UserAgent {
		t.Fatalf("User-Agent %q", ua)
	}
}

func TestBreakerOpensThenTrialsThenCloses(t *testing.T) {
	s := newServer(t)
	clk := &clock{now: time.Unix(0, 0)}
	c := newClient(s, clk)
	ctx := context.Background()
	s.status.Store(503)
	for range 5 {
		c.Get(ctx, Slingshot, s.URL)
	}
	before := s.calls.Load()
	if _, err := c.Get(ctx, Slingshot, s.URL); !errors.Is(err, ErrOpen) {
		t.Fatalf("err = %v, want ErrOpen", err)
	}
	if s.calls.Load() != before {
		t.Fatal("called a service whose breaker is open")
	}
	if h := c.Health(); len(h) != 1 || !h[0].Open || h[0].LastErr == "" || !h[0].Since.Equal(time.Unix(0, 0)) {
		t.Fatalf("health %+v", h)
	}

	// Cooldown over, still down: one trial, then a longer wait.
	clk.Add(10 * time.Second)
	if _, err := c.Get(ctx, Slingshot, s.URL); err == nil || errors.Is(err, ErrOpen) {
		t.Fatalf("trial err = %v, want the service's error", err)
	}
	clk.Add(10 * time.Second)
	if _, err := c.Get(ctx, Slingshot, s.URL); !errors.Is(err, ErrOpen) {
		t.Fatalf("err = %v, want ErrOpen during the doubled cooldown", err)
	}
	// A failed trial doesn't move when the outage began.
	if h := c.Health(); !h[0].Since.Equal(time.Unix(0, 0)) {
		t.Fatalf("since %v", h[0].Since)
	}

	// Back up: the next trial closes it.
	s.status.Store(200)
	clk.Add(10 * time.Second)
	if _, err := c.Get(ctx, Slingshot, s.URL); err != nil {
		t.Fatalf("trial err = %v", err)
	}
	if _, err := c.Get(ctx, Slingshot, s.URL); err != nil {
		t.Fatalf("after recovery err = %v", err)
	}
	if h := c.Health(); h[0].Open || h[0].Failures != 0 {
		t.Fatalf("health %+v", h)
	}
}

// A 404 or 400 is an answer: the service is up.
func TestClientErrorsDontCount(t *testing.T) {
	s := newServer(t)
	c := newClient(s, &clock{now: time.Unix(0, 0)})
	s.status.Store(404)
	for range 10 {
		_, err := c.Get(context.Background(), PLC, s.URL)
		if !IsNotFound(err) {
			t.Fatalf("err = %v, want not found", err)
		}
	}
	if h := c.Health(); h[0].Open || h[0].Failures != 0 {
		t.Fatalf("health %+v", h)
	}
}

func TestTimeoutCountsButCallerCancelDoesNot(t *testing.T) {
	s := newServer(t)
	c := newClient(s, &clock{now: time.Unix(0, 0)})
	s.delay.Store(int64(time.Second)) // longer than the 200ms limit

	c.Get(context.Background(), Constellation, s.URL)
	if h := c.Health(); h[0].Failures != 1 {
		t.Fatalf("timeout: failures %d, want 1", h[0].Failures)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	c.Get(ctx, Constellation, s.URL)
	if h := c.Health(); h[0].Failures != 1 {
		t.Fatalf("caller's own deadline: failures %d, want still 1", h[0].Failures)
	}
}

func TestBodyIsCapped(t *testing.T) {
	s := newServer(t)
	clk := &clock{now: time.Unix(0, 0)}
	c := New(Config{HTTP: s.Client(), Now: clk.Now, MaxBody: 10})
	s.body.Store(strings.Repeat("x", 100))
	if _, err := c.Get(context.Background(), AppView, s.URL); err == nil {
		t.Fatal("no error for an oversized body")
	}
}

// One PDS down doesn't skip the others; Health sums them up.
func TestPDSBreakersArePerHost(t *testing.T) {
	down, up := newServer(t), newServer(t)
	down.status.Store(500)
	clk := &clock{now: time.Unix(0, 0)}
	c := New(Config{HTTP: down.Client(), Now: clk.Now})
	ctx := context.Background()
	for range 5 {
		c.Get(ctx, PDS, down.URL+"/xrpc/x")
	}
	if _, err := c.Get(ctx, PDS, down.URL+"/xrpc/x"); !errors.Is(err, ErrOpen) {
		t.Fatalf("down host: err = %v, want ErrOpen", err)
	}
	if _, err := c.Get(ctx, PDS, up.URL+"/xrpc/x"); err != nil {
		t.Fatalf("other host: err = %v", err)
	}
	h := c.Health()
	if len(h) != 1 || h[0].Name != PDS || h[0].Hosts != 2 || h[0].OpenHosts != 1 {
		t.Fatalf("health %+v", h)
	}
}

func TestOnlyOneTrialAtATime(t *testing.T) {
	s := newServer(t)
	clk := &clock{now: time.Unix(0, 0)}
	c := newClient(s, clk)
	ctx := context.Background()
	s.status.Store(500)
	for range 5 {
		c.Get(ctx, AppView, s.URL)
	}
	clk.Add(10 * time.Second)
	s.status.Store(200)
	s.delay.Store(int64(100 * time.Millisecond))
	done := make(chan struct{})
	go func() { c.Get(ctx, AppView, s.URL); close(done) }()
	time.Sleep(30 * time.Millisecond) // the trial is in flight
	if _, err := c.Get(ctx, AppView, s.URL); !errors.Is(err, ErrOpen) {
		t.Fatalf("second call during the trial: err = %v, want ErrOpen", err)
	}
	<-done
}

func TestFirstFallsThrough(t *testing.T) {
	var order []string
	err := First(context.Background(),
		func(context.Context) error { order = append(order, "a"); return errors.New("a down") },
		func(context.Context) error { order = append(order, "b"); return nil },
		func(context.Context) error { order = append(order, "c"); return nil },
	)
	if err != nil || strings.Join(order, "") != "ab" {
		t.Fatalf("err %v, order %v", err, order)
	}
	err = First(context.Background(), func(context.Context) error { return errors.New("x") })
	if err == nil || err.Error() != "x" {
		t.Fatalf("err %v, want the last attempt's", err)
	}
}

// A service that hangs opens its breaker even when every caller has a
// budget shorter than the call's own limit (enrichment's 1.5s vs 3s).
func TestHangsUnderCallerBudgetOpenTheBreaker(t *testing.T) {
	s := newServer(t)
	s.delay.Store(int64(10 * time.Second))
	c := New(Config{HTTP: s.Client()}) // 3s per call
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer cancel()
			c.Get(ctx, Slingshot, s.URL)
		}()
	}
	wg.Wait()
	if h := c.Health(); len(h) != 1 || !h[0].Open {
		t.Fatalf("health %+v, want open", h)
	}
}

// A caller that cancels says nothing about the service, however long it waited.
func TestCancelIsNoVerdict(t *testing.T) {
	s := newServer(t)
	s.delay.Store(int64(time.Second))
	c := newClient(s, &clock{now: time.Unix(0, 0)})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(150*time.Millisecond, cancel)
	c.Get(ctx, AppView, s.URL)
	if h := c.Health(); len(h) != 1 || h[0].Failures != 0 {
		t.Fatalf("health %+v", h)
	}
}

func TestOnlyRecordNotFoundIsNotFound(t *testing.T) {
	for _, tc := range []struct {
		code int
		body string
		want bool
	}{
		{404, "", true},
		{400, `{"error":"RecordNotFound","message":"x"}`, true},
		{400, `{"error":"InvalidRequest"}`, false},
		{400, "bad", false},
		{500, `{"error":"RecordNotFound"}`, false},
	} {
		if got := IsNotFound(&StatusError{Code: tc.code, Body: tc.body}); got != tc.want {
			t.Errorf("%d %s: got %v", tc.code, tc.body, got)
		}
	}
}

func TestUnreachable(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{ErrOpen, true},
		{context.DeadlineExceeded, true},
		{&StatusError{Code: 502}, true},
		{&StatusError{Code: 429}, true},
		{&StatusError{Code: 400, Body: `{"error":"AccountTakedown"}`}, false},
		{&StatusError{Code: 404}, false},
	} {
		if got := Unreachable(tc.err); got != tc.want {
			t.Errorf("%v: got %v", tc.err, got)
		}
	}
	if IsRecordNotFound(&StatusError{Code: 404}) || !IsRecordNotFound(&StatusError{Code: 400, Body: `{"error":"RecordNotFound"}`}) {
		t.Error("IsRecordNotFound")
	}
}

func TestIdleHostBreakersArePruned(t *testing.T) {
	c := New(Config{})
	c.breaker(PDS+":down.example").done(c.cfg, nil)
	down := c.breaker(PDS + ":down.example")
	down.openUntil = time.Now().Add(time.Hour)
	for i := range maxBreakers + 10 {
		c.breaker(fmt.Sprintf("%s:h%d.example", PDS, i))
	}
	c.mu.Lock()
	n := len(c.breakers)
	_, kept := c.breakers[PDS+":down.example"]
	c.mu.Unlock()
	if n > maxBreakers || !kept {
		t.Fatalf("%d breakers, open one kept: %v", n, kept)
	}
}

func TestPerServiceTimeout(t *testing.T) {
	s := newServer(t)
	s.delay.Store(int64(300 * time.Millisecond))
	c := New(Config{HTTP: s.Client(), Timeout: time.Second, Timeouts: map[string]time.Duration{Slingshot: 50 * time.Millisecond}})
	if _, err := c.Get(context.Background(), Slingshot, s.URL); err == nil {
		t.Fatal("slingshot: no timeout")
	}
	if _, err := c.Get(context.Background(), AppView, s.URL); err != nil {
		t.Fatalf("appview: %v", err)
	}
}
