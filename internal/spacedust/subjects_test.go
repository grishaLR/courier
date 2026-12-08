package spacedust

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The client asks for nothing in its URL, sends the real subjects once
// connected and again when they change, and passes on what arrives.
func TestSubjectClient(t *testing.T) {
	var mu sync.Mutex
	var query string
	var updates []optionsUpdate
	conns := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		query = r.URL.RawQuery
		mu.Unlock()
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		conns <- conn
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var u optionsUpdate
			json.Unmarshal(msg, &u)
			mu.Lock()
			updates = append(updates, u)
			mu.Unlock()
		}
	}))
	defer srv.Close()

	got := make(chan *Event, 1)
	c := NewSubjectClient("spacedust-threads", []string{"ws" + strings.TrimPrefix(srv.URL, "http")},
		[]string{"app.bsky.feed.post:reply.root.uri"}, func(e *Event) { got <- e }, nil)
	c.SetSubjects([]string{"at://did:plc:a/app.bsky.feed.post/r1"}) // before connecting
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	conn := <-conns

	waitFor := func(n int) []optionsUpdate {
		t.Helper()
		for i := 0; i < 200; i++ {
			mu.Lock()
			u := append([]optionsUpdate(nil), updates...)
			mu.Unlock()
			if len(u) >= n {
				return u
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("waited for %d updates", n)
		return nil
	}
	u := waitFor(1)
	mu.Lock()
	q := query
	mu.Unlock()
	if !strings.Contains(q, "wantedSubjects=at%3A%2F%2Fdid%3Aweb%3Acourier.social%2Fnone%2Fnone") || strings.Contains(q, "r1") {
		t.Fatalf("url asks for %s", q)
	}
	if u[0].Type != "options_update" || len(u[0].Payload.WantedSubjects) != 1 || u[0].Payload.WantedSubjects[0] != "at://did:plc:a/app.bsky.feed.post/r1" ||
		len(u[0].Payload.WantedSources) != 1 {
		t.Fatalf("on connect: %+v", u[0])
	}
	c.SetSubjects([]string{"at://did:plc:a/app.bsky.feed.post/r1"}) // unchanged: nothing sent
	c.SetSubjects(nil)                                              // none: asks for nothing, not everything
	u = waitFor(2)
	if len(u) != 2 || len(u[1].Payload.WantedSubjects) != 1 || u[1].Payload.WantedSubjects[0] != nothing {
		t.Fatalf("emptied: %+v", u)
	}

	conn.WriteMessage(websocket.TextMessage, []byte(`{"kind":"link","link":{"operation":"create","source":"app.bsky.feed.post:reply.root.uri","source_record":"at://did:plc:b/app.bsky.feed.post/x","subject":"at://did:plc:a/app.bsky.feed.post/r1"}}`))
	select {
	case e := <-got:
		if e.Link.SourceRecord != "at://did:plc:b/app.bsky.feed.post/x" {
			t.Fatalf("%+v", e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no event")
	}
}
