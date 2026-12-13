package spacedust

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// With hundreds of DIDs (users and Tangled repos) the subscribe URL stays
// short: it names one DID, and the full filter, every DID and source, is
// the first message on the connection.
func TestFiltersAreSentAfterConnecting(t *testing.T) {
	type seen struct {
		url string
		msg []byte
	}
	got := make(chan seen, 1)
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.URL.String()) > 8000 {
			w.WriteHeader(http.StatusRequestURITooLong)
			return
		}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, msg, err := conn.ReadMessage()
		if err == nil {
			got <- seen{r.URL.String(), msg}
		}
		conn.ReadMessage() // hold the connection open
	}))
	defer srv.Close()

	var dids []string
	for i := 0; i < 300; i++ {
		dids = append(dids, fmt.Sprintf("did:plc:%024d", i))
	}
	c := NewClient([]string{"ws" + strings.TrimPrefix(srv.URL, "http")}, dids, func(*Event) {})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	var s seen
	select {
	case s = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("no filter message")
	}
	if n := strings.Count(s.url, "wantedSubjectDids="); n != 1 {
		t.Fatalf("URL names %d DIDs", n)
	}
	var m struct {
		Type    string `json:"type"`
		Payload struct {
			WantedSources     []string `json:"wantedSources"`
			WantedSubjectDids []string `json:"wantedSubjectDids"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(s.msg, &m); err != nil {
		t.Fatal(err)
	}
	if m.Type != "options_update" || len(m.Payload.WantedSubjectDids) != 300 || len(m.Payload.WantedSources) != len(c.Sources()) || len(m.Payload.WantedSources) == 0 {
		t.Fatalf("filter: type %q, %d DIDs, %d sources", m.Type, len(m.Payload.WantedSubjectDids), len(m.Payload.WantedSources))
	}
}

// With no DIDs yet the URL still names one (a placeholder): none would mean
// everyone's events.
func TestNoDIDsIsNotEveryone(t *testing.T) {
	c := NewClient([]string{"wss://example.test/subscribe"}, nil, func(*Event) {})
	if u := c.buildURL("wss://example.test/subscribe"); !strings.Contains(u, "wantedSubjectDids=did%3Aweb%3Acourier.invalid") {
		t.Fatalf("url: %s", u)
	}
}
