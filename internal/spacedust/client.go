package spacedust

import (
	"context"
	"encoding/json"
	"log"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/grishalr/courier-social/internal/wsloop"
)

// Event is the raw Spacedust WebSocket message.
type Event struct {
	Kind   string `json:"kind"`   // "link"
	Origin string `json:"origin"` // "live" or "backfill"
	Link   Link   `json:"link"`
}

// Link represents an extracted interaction.
type Link struct {
	Operation    string `json:"operation"`     // "create" or "delete"
	Source       string `json:"source"`        // e.g., "app.bsky.feed.like:subject.uri"
	SourceRecord string `json:"source_record"` // AT URI of the record that created the link
	SourceRev    string `json:"source_rev"`
	Subject      string `json:"subject"` // the target AT URI or DID
}

// Collection returns the collection from the source (before the colon).
func (l *Link) Collection() string {
	parts := strings.SplitN(l.Source, ":", 2)
	return parts[0]
}

// SourceDID extracts the DID of the actor from the source_record AT URI.
func (l *Link) SourceDID() string {
	// at://did:plc:xxx/collection/rkey → did:plc:xxx
	stripped := strings.TrimPrefix(l.SourceRecord, "at://")
	parts := strings.SplitN(stripped, "/", 2)
	if len(parts) > 0 {
		return parts[0]
	}
	return ""
}

// SourceRKey extracts the rkey from the source_record AT URI.
func (l *Link) SourceRKey() string {
	stripped := strings.TrimPrefix(l.SourceRecord, "at://")
	parts := strings.Split(stripped, "/")
	if len(parts) == 3 {
		return parts[2]
	}
	return ""
}

// Source defines a link source to subscribe to.
type Source string

var DefaultSources = []Source{
	"app.bsky.feed.like:subject.uri",
	"app.bsky.feed.repost:subject.uri",
	"app.bsky.feed.post:reply.parent.uri",
	"app.bsky.feed.post:embed.record.uri",
	"app.bsky.feed.post:embed.record.record.uri", // quote with media
	"app.bsky.feed.post:facets.features.did",
	"app.bsky.graph.follow:subject",
	// Tangled. Newer stars name the repo's own DID (subject.did), which
	// no user has: those can't reach the owner until repo DIDs are mapped
	// to owners (their sh.tangled.repo records list repoDid).
	"sh.tangled.feed.reaction:subject",
	"sh.tangled.feed.star:subject",
	"sh.tangled.repo.issue.comment:issue",
	"sh.tangled.repo.pull.comment:pull",
	// Grain (subject is a bare at-uri)
	"social.grain.comment:subject",
	"social.grain.favorite:subject",
	// Arabica
	"social.arabica.alpha.like:subject.uri",
	"social.arabica.alpha.comment:subject.uri",
}

type Client struct {
	sources []Source
	dids    map[string]bool
	mu      sync.RWMutex
	onEvent func(*Event)
	instant bool
	onGap   func(from, to time.Time, requested bool)
	loop    *wsloop.Loop
}

type Option func(*Client)

func WithInstant(instant bool) Option {
	return func(c *Client) {
		c.instant = instant
	}
}

// WithOnGap is called on every reconnect after the first, with the stretch
// the subscription missed (Spacedust can't replay); requested means it was
// only a Reconnect, so from is exact. It must return quickly.
func WithOnGap(f func(from, to time.Time, requested bool)) Option {
	return func(c *Client) {
		c.onGap = f
	}
}

func WithSources(sources []Source) Option {
	return func(c *Client) {
		c.sources = sources
	}
}

// NewClient subscribes to the first of urls that works. A filtered
// subscription can be quiet for minutes, so there is no idle timeout:
// pings detect a dead connection.
func NewClient(urls []string, dids []string, onEvent func(*Event), opts ...Option) *Client {
	didSet := make(map[string]bool, len(dids))
	for _, d := range dids {
		didSet[d] = true
	}
	c := &Client{
		sources: DefaultSources,
		dids:    didSet,
		onEvent: onEvent,
	}
	for _, opt := range opts {
		opt(c)
	}
	c.loop = wsloop.New(wsloop.Config{
		Name:      "spacedust",
		URLs:      urls,
		BuildURL:  c.buildURL,
		OnMessage: c.handle,
		OnGap:     c.onGap,
		OnConnect: c.sendOptions,
	})
	return c
}

// Sources returns the link sources this client subscribes to
// ("collection:path"): the catalog's, or DefaultSources without one.
func (c *Client) Sources() []string {
	out := make([]string, len(c.sources))
	for i, src := range c.sources {
		out[i] = string(src)
	}
	return out
}

func (c *Client) buildURL(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	q := u.Query()

	for _, src := range c.sources {
		q.Add("wantedSources", string(src))
	}

	// One DID in the URL; the rest come in sendOptions once connected (a
	// URL with every DID, users and Tangled repos, is too long: HTTP 414).
	// Never none: no DIDs would mean everyone's events until the update.
	q.Add("wantedSubjectDids", c.firstDID())

	if c.instant {
		q.Set("instant", "true")
	}

	u.RawQuery = q.Encode()
	return u.String()
}

// placeholderDID stands in for "no one" when no DID is watched yet.
const placeholderDID = "did:web:courier.invalid"

// firstDID is one watched DID (the smallest, so it's stable), or the
// placeholder.
func (c *Client) firstDID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	first := ""
	for did := range c.dids {
		if first == "" || did < first {
			first = did
		}
	}
	if first == "" {
		return placeholderDID
	}
	return first
}

// optionsMessage is the full filter: Spacedust replaces the whole filter
// with it (sources included), for up to 10,000 DIDs.
func (c *Client) optionsMessage() []byte {
	sources := make([]string, len(c.sources))
	for i, src := range c.sources {
		sources[i] = string(src)
	}
	c.mu.RLock()
	dids := make([]string, 0, len(c.dids))
	for did := range c.dids {
		dids = append(dids, did)
	}
	c.mu.RUnlock()
	if len(dids) == 0 {
		dids = append(dids, placeholderDID)
	}
	sort.Strings(dids)
	msg, _ := json.Marshal(map[string]any{
		"type": "options_update",
		"payload": map[string]any{
			"wantedSources":     sources,
			"wantedSubjectDids": dids,
		},
	})
	return msg
}

// sendOptions sends the full filter on a new connection. If it can't, the
// connection only covers the URL's one DID: start over.
func (c *Client) sendOptions() {
	if err := c.loop.Send(c.optionsMessage()); err != nil {
		log.Printf("spacedust: sending filters: %v; reconnecting", err)
		c.loop.Reconnect()
	}
}

// Run keeps the subscription alive until ctx is done.
func (c *Client) Run(ctx context.Context) error {
	return c.loop.Run(ctx)
}

func (c *Client) handle(msg []byte) {
	var event Event
	if err := json.Unmarshal(msg, &event); err != nil {
		log.Printf("spacedust: unmarshal error: %v", err)
		return
	}
	// Only process create operations
	if event.Link.Operation != "create" {
		return
	}
	c.onEvent(&event)
}

// Health reports the connection state.
func (c *Client) Health() wsloop.Health {
	return c.loop.Health()
}

func (c *Client) AddDID(did string) {
	c.mu.Lock()
	c.dids[did] = true
	c.mu.Unlock()
}

func (c *Client) RemoveDID(did string) {
	c.mu.Lock()
	delete(c.dids, did)
	c.mu.Unlock()
}

// Reconnect reconnects at once so the watched DIDs take effect.
func (c *Client) Reconnect() {
	c.loop.Reconnect()
}
