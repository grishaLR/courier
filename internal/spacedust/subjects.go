package spacedust

import (
	"context"
	"encoding/json"
	"log"
	"net/url"
	"sort"
	"sync"
	"time"

	"github.com/grishalr/courier-social/internal/wsloop"
)

// nothing is a subject no link has. Spacedust reads an empty filter as
// "everything", so a client with no subjects asks for this instead.
const nothing = "at://did:web:courier.social/none/none"

// SubjectClient follows links to exact records (wantedSubjects) through
// some sources: every reply in the threads people follow, by their root.
// The subjects are sent inside the socket, so their number doesn't grow
// the URL, and changes apply without reconnecting.
type SubjectClient struct {
	sources  []string
	mu       sync.Mutex
	subjects map[string]bool
	onEvent  func(*Event)
	loop     *wsloop.Loop
}

// NewSubjectClient subscribes to links from sources whose subject is one
// of SetSubjects'. name labels its logs and status.
func NewSubjectClient(name string, urls, sources []string, onEvent func(*Event),
	onGap func(from, to time.Time, requested bool)) *SubjectClient {
	c := &SubjectClient{sources: sources, subjects: map[string]bool{}, onEvent: onEvent}
	c.loop = wsloop.New(wsloop.Config{
		Name:      name,
		URLs:      urls,
		BuildURL:  c.buildURL,
		OnMessage: c.handle,
		OnGap:     onGap,
		OnConnect: func() { c.send() },
	})
	return c
}

// The URL asks for nothing; the real set follows on connect.
func (c *SubjectClient) buildURL(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	q := u.Query()
	for _, s := range c.sources {
		q.Add("wantedSources", s)
	}
	q.Add("wantedSubjects", nothing)
	u.RawQuery = q.Encode()
	return u.String()
}

type optionsUpdate struct {
	Type    string        `json:"type"`
	Payload updatePayload `json:"payload"`
}

type updatePayload struct {
	WantedSubjects []string `json:"wantedSubjects"`
	WantedSources  []string `json:"wantedSources"`
}

// UpdateMessage is the options update for subjects through sources:
// Spacedust replaces its whole filter with it.
func UpdateMessage(subjects, sources []string) []byte {
	if len(subjects) == 0 {
		subjects = []string{nothing}
	}
	b, _ := json.Marshal(optionsUpdate{Type: "options_update",
		Payload: updatePayload{WantedSubjects: subjects, WantedSources: sources}})
	return b
}

func (c *SubjectClient) send() {
	msg := UpdateMessage(c.Subjects(), c.sources)
	if err := c.loop.Send(msg); err != nil && err != wsloop.ErrNotConnected {
		log.Printf("spacedust: options update: %v; reconnecting", err)
		c.loop.Reconnect()
	}
}

// SetSubjects replaces the subjects followed, applying them at once when
// they changed.
func (c *SubjectClient) SetSubjects(subjects []string) {
	next := make(map[string]bool, len(subjects))
	for _, s := range subjects {
		next[s] = true
	}
	c.mu.Lock()
	same := len(next) == len(c.subjects)
	for s := range next {
		if !c.subjects[s] {
			same = false
			break
		}
	}
	c.subjects = next
	c.mu.Unlock()
	if !same {
		c.send()
	}
}

// Has reports whether subject is followed, without copying the set.
func (c *SubjectClient) Has(subject string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.subjects[subject]
}

// Subjects returns the subjects followed, sorted.
func (c *SubjectClient) Subjects() []string {
	c.mu.Lock()
	out := make([]string, 0, len(c.subjects))
	for s := range c.subjects {
		out = append(out, s)
	}
	c.mu.Unlock()
	sort.Strings(out)
	return out
}

func (c *SubjectClient) handle(msg []byte) {
	var event Event
	if err := json.Unmarshal(msg, &event); err != nil {
		log.Printf("spacedust: unmarshal error: %v", err)
		return
	}
	if event.Link.Operation != "create" {
		return
	}
	c.onEvent(&event)
}

// Run keeps the subscription alive until ctx is done.
func (c *SubjectClient) Run(ctx context.Context) error { return c.loop.Run(ctx) }

// Health reports the connection state.
func (c *SubjectClient) Health() wsloop.Health { return c.loop.Health() }
