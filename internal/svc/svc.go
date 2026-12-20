// Package svc is Courier's client for the outside services it reads from:
// Bluesky's AppView, the PLC directory, users' PDSes, and microcosm's
// Constellation and Slingshot.
//
// Every call has a time limit and a cap on how much it reads, and carries
// Courier's User-Agent. Each service has a circuit breaker: after a run of
// failures the service is skipped for a while (ErrOpen) so callers move to
// their fallback straight away instead of waiting on a timeout, and one
// trial call is let through when the wait is over. PDSes get a breaker per
// host, since one PDS being down says nothing about the others.
package svc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/grishalr/courier-social/internal/netguard"
)

// UserAgent identifies Courier to the services it calls.
const UserAgent = "Courier/1.0 (+https://courier.social)"

// Service names. PDS calls are keyed by host under PDS.
const (
	AppView       = "bsky-appview"
	PLC           = "plc"
	PDS           = "pds"
	DIDWeb        = "did-web" // did:web documents, per host
	Constellation = "constellation"
	Slingshot     = "slingshot"
	// AppViewStatus is the AppView asked who follows a status's poster or
	// a streamer: its own breaker, so a burst of those can't trip the one every
	// notification's profile and hydration calls go through.
	AppViewStatus = "bsky-appview-status"
)

// ErrOpen is returned without making a call while a service's breaker is
// open: it has failed repeatedly and is being given time to recover.
var ErrOpen = errors.New("service temporarily skipped after repeated failures")

// StatusError is a response other than 2xx.
type StatusError struct {
	Code int
	Body string
}

func (e *StatusError) Error() string { return fmt.Sprintf("status %d: %.200s", e.Code, e.Body) }

// IsNotFound reports whether err says the thing asked for doesn't exist: a
// 404, or a 400 carrying atproto's RecordNotFound. Other 400s (a bad
// request) aren't: a fallback may still answer.
func IsNotFound(err error) bool {
	var se *StatusError
	if !errors.As(err, &se) {
		return false
	}
	if se.Code == http.StatusNotFound {
		return true
	}
	var body struct {
		Error string `json:"error"`
	}
	return se.Code == http.StatusBadRequest && json.Unmarshal([]byte(se.Body), &body) == nil && body.Error == "RecordNotFound"
}

// IsRecordNotFound reports whether err is atproto's RecordNotFound (a 400):
// the record doesn't exist. Unlike IsNotFound, a bare 404 isn't: from an
// XRPC service that means a wrong route.
func IsRecordNotFound(err error) bool {
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusBadRequest {
		return false
	}
	var body struct {
		Error string `json:"error"`
	}
	return json.Unmarshal([]byte(se.Body), &body) == nil && body.Error == "RecordNotFound"
}

// Unreachable reports whether err means the service couldn't give an
// answer (skipped while its breaker is open, a network error or timeout,
// a 5xx or 429), as opposed to answering with a 4xx. A fallback may stand
// in for the first, not the second.
func Unreachable(err error) bool {
	if err == nil {
		return false
	}
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code >= 500 || se.Code == http.StatusTooManyRequests
	}
	return true
}

// Config tunes the client. Zero values take the defaults.
type Config struct {
	// Timeout per call. Default 3s.
	Timeout time.Duration
	// Timeouts overrides Timeout for some services. Default: Slingshot and
	// the AppView 1s, since each is tried before a fallback within one
	// enrichment budget (1.5s); Constellation 1s, since a block check
	// waits on it before a push (it answers in ~100ms).
	Timeouts map[string]time.Duration
	// MaxBody is the most read from one response. Default 2 MiB.
	MaxBody int64
	// FailuresToOpen is how many failures in a row open a breaker.
	// Default 5.
	FailuresToOpen int
	// MinCooldown and MaxCooldown bound how long an open breaker skips
	// calls; the cooldown doubles each time a trial call fails.
	// Defaults 15s and 5m.
	MinCooldown, MaxCooldown time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// HTTP overrides the transport (tests). Default: a client that only
	// connects to public addresses (netguard).
	HTTP *http.Client
}

// Client makes calls to outside services. Safe for concurrent use.
type Client struct {
	cfg  Config
	http *http.Client

	mu       sync.Mutex
	breakers map[string]*breaker
}

// New returns a client with cfg's defaults filled in.
func New(cfg Config) *Client {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 3 * time.Second
	}
	if cfg.Timeouts == nil {
		cfg.Timeouts = map[string]time.Duration{Slingshot: time.Second, AppView: time.Second, Constellation: time.Second}
	}
	if cfg.MaxBody <= 0 {
		cfg.MaxBody = 2 << 20
	}
	if cfg.FailuresToOpen <= 0 {
		cfg.FailuresToOpen = 5
	}
	if cfg.MinCooldown <= 0 {
		cfg.MinCooldown = 15 * time.Second
	}
	if cfg.MaxCooldown <= 0 {
		cfg.MaxCooldown = 5 * time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	h := cfg.HTTP
	if h == nil {
		// The overall limit comes from each call's context; this is a
		// backstop.
		h = netguard.NewClient(30 * time.Second)
	}
	return &Client{cfg: cfg, http: h, breakers: map[string]*breaker{}}
}

// perHost services get a breaker per host.
var perHost = map[string]bool{PDS: true, DIDWeb: true}

// key is the breaker a call to service at rawURL uses.
func key(service, rawURL string) string {
	if !perHost[service] {
		return service
	}
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		return service + ":" + u.Host
	}
	return service
}

// Get fetches rawURL from service and returns the body of a 2xx response.
func (c *Client) Get(ctx context.Context, service, rawURL string) ([]byte, error) {
	k := key(service, rawURL)
	b := c.breaker(k)
	if !b.allow(c.cfg.Now()) {
		return nil, fmt.Errorf("%s: %w", k, ErrOpen)
	}

	parent := ctx
	start := time.Now()
	limit := c.cfg.Timeout
	if t, ok := c.cfg.Timeouts[service]; ok {
		limit = t
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		b.done(c.cfg, nil) // our mistake, not the service's
		return nil, err
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		if c.noVerdict(parent, start, limit) {
			b.release()
			return nil, err
		}
		b.done(c.cfg, err) // includes this call's own time limit
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, c.cfg.MaxBody+1))
	if err != nil {
		if c.noVerdict(parent, start, limit) {
			b.release()
		} else {
			b.done(c.cfg, err)
		}
		return nil, err
	}
	if int64(len(body)) > c.cfg.MaxBody {
		b.done(c.cfg, nil) // it answered; the answer is just too big
		return nil, fmt.Errorf("%s: response over %d bytes", k, c.cfg.MaxBody)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		se := &StatusError{Code: resp.StatusCode, Body: string(body)}
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			b.done(c.cfg, se)
		} else {
			b.done(c.cfg, nil) // a 4xx is an answer
		}
		return nil, se
	}
	b.done(c.cfg, nil)
	return body, nil
}

// noVerdict reports whether a failed call says nothing about the service:
// the caller canceled it, or the caller's own deadline cut it short before
// it had waited long. A caller deadline that ran out after a real wait
// (min(1s, half the time limit)) counts: callers with short budgets, like
// enrichment, would otherwise never let a hanging service open its breaker.
func (c *Client) noVerdict(parent context.Context, start time.Time, limit time.Duration) bool {
	switch {
	case parent.Err() == nil:
		return false
	case errors.Is(parent.Err(), context.DeadlineExceeded):
		return time.Since(start) < min(time.Second, limit/2)
	default:
		return true
	}
}

// GetJSON fetches rawURL from service and decodes the body into out.
func (c *Client) GetJSON(ctx context.Context, service, rawURL string, out any) error {
	body, err := c.Get(ctx, service, rawURL)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

// First runs each attempt in order until one succeeds, and returns the last
// error if none does. Use it for ordered fallbacks: each attempt is usually
// a call to a different service, and an open breaker fails at once.
func First(ctx context.Context, attempts ...func(context.Context) error) error {
	err := errors.New("no attempts")
	for _, try := range attempts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err = try(ctx); err == nil {
			return nil
		}
	}
	return err
}

// maxBreakers caps the per-host breakers: whoever controls a DID picks its
// did:web host (and PDS), so the set of hosts is open-ended.
const maxBreakers = 5000

func (c *Client) breaker(k string) *breaker {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.breakers[k]
	if b == nil {
		if len(c.breakers) >= maxBreakers {
			c.pruneLocked()
		}
		b = &breaker{}
		c.breakers[k] = b
	}
	return b
}

// pruneLocked drops per-host breakers that are closed and idle: they hold
// no state worth keeping. Open ones stay, so a down host is still skipped.
func (c *Client) pruneLocked() {
	for k, b := range c.breakers {
		if !strings.Contains(k, ":") {
			continue
		}
		b.mu.Lock()
		idle := b.openUntil.IsZero() && !b.trial
		b.mu.Unlock()
		if idle {
			delete(c.breakers, k)
		}
	}
}

// Health is one service's state, for /status.
type Health struct {
	Name     string    `json:"name"`
	Open     bool      `json:"open"` // being skipped after repeated failures
	Failures int       `json:"failures"`
	LastOK   time.Time `json:"lastOk,omitzero"`
	LastFail time.Time `json:"lastFail,omitzero"`
	LastErr  string    `json:"lastError,omitempty"`
	// Since is when the breaker opened, while it's open.
	Since time.Time `json:"since,omitzero"`
	// Hosts and OpenHosts summarise the per-host PDS breakers.
	Hosts     int `json:"hosts,omitempty"`
	OpenHosts int `json:"openHosts,omitempty"`
}

// Health returns every named service's state, with per-host services (PDS,
// did:web) summarised as one entry each.
func (c *Client) Health() []Health {
	c.mu.Lock()
	keys := make([]string, 0, len(c.breakers))
	for k := range c.breakers {
		keys = append(keys, k)
	}
	c.mu.Unlock()
	sort.Strings(keys)

	summary := map[string]*Health{}
	var out []Health
	for _, k := range keys {
		h := c.breaker(k).snapshot(k)
		name, _, hosted := strings.Cut(k, ":")
		if !perHost[name] {
			out = append(out, h)
			continue
		}
		sum := summary[name]
		if sum == nil {
			sum = &Health{Name: name}
			summary[name] = sum
		}
		if hosted {
			sum.Hosts++
			if h.Open {
				sum.OpenHosts++
			}
		}
		if h.LastOK.After(sum.LastOK) {
			sum.LastOK = h.LastOK
		}
		if h.LastFail.After(sum.LastFail) {
			sum.LastFail, sum.LastErr = h.LastFail, h.LastErr
		}
	}
	for _, name := range []string{PDS, DIDWeb} {
		if sum := summary[name]; sum != nil {
			out = append(out, *sum)
		}
	}
	return out
}

// breaker tracks one service.
type breaker struct {
	mu        sync.Mutex
	failures  int // in a row
	openUntil time.Time
	cooldown  time.Duration
	trial     bool // a trial call is in flight
	lastOK    time.Time
	lastFail  time.Time
	lastErr   string
	openedAt  time.Time // when it last went from closed to open
}

// allow reports whether a call may go ahead: always while closed; while
// open, none until the cooldown ends, then one trial at a time.
func (b *breaker) allow(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.openUntil.IsZero() {
		return true
	}
	if now.Before(b.openUntil) || b.trial {
		return false
	}
	b.trial = true
	return true
}

// release ends a call without a verdict on the service.
func (b *breaker) release() {
	b.mu.Lock()
	b.trial = false
	b.mu.Unlock()
}

// done records a call's result: err nil means the service answered.
func (b *breaker) done(cfg Config, err error) {
	now := cfg.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	wasTrial := b.trial
	b.trial = false
	if err == nil {
		b.failures = 0
		b.openUntil = time.Time{}
		b.cooldown = 0
		b.openedAt = time.Time{}
		b.lastOK = now
		return
	}
	b.failures++
	b.lastFail, b.lastErr = now, err.Error()
	switch {
	case wasTrial:
		// Still down: wait longer.
		b.cooldown = min(b.cooldown*2, cfg.MaxCooldown)
		b.openUntil = now.Add(b.cooldown)
	case b.openUntil.IsZero() && b.failures >= cfg.FailuresToOpen:
		b.cooldown = cfg.MinCooldown
		b.openUntil = now.Add(b.cooldown)
		b.openedAt = now
	}
}

func (b *breaker) snapshot(name string) Health {
	b.mu.Lock()
	defer b.mu.Unlock()
	return Health{
		Name:     name,
		Open:     !b.openUntil.IsZero(),
		Failures: b.failures,
		LastOK:   b.lastOK,
		LastFail: b.lastFail,
		LastErr:  b.lastErr,
		Since:    b.openedAt,
	}
}
