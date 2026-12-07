package jetstream

import (
	"net/url"
	"strconv"
	"testing"
)

func TestBuildURL(t *testing.T) {
	const cursor = int64(1_700_000_000_000_000)
	a := "wss://a.example/subscribe"
	b := "wss://b.example/subscribe?compress=false"

	c := NewClient([]string{a, b}, nil, func(*Event) {},
		WithCollections([]string{"app.bsky.graph.block", "sh.tangled.repo.issue"}),
		WithCursor(cursor))

	get := func(base string) url.Values {
		t.Helper()
		u, err := url.Parse(c.buildURL(base))
		if err != nil {
			t.Fatal(err)
		}
		return u.Query()
	}

	q := get(a)
	if got := q["wantedCollections"]; len(got) != 2 || got[0] != "app.bsky.graph.block" {
		t.Fatalf("wantedCollections = %v", got)
	}
	if got, want := q.Get("cursor"), strconv.FormatInt(cursor-rewindSameURL.Microseconds(), 10); got != want {
		t.Fatalf("first connect cursor = %s, want %s", got, want)
	}
	if got, want := get(a).Get("cursor"), strconv.FormatInt(cursor-rewindSameURL.Microseconds(), 10); got != want {
		t.Fatalf("same-URL reconnect cursor = %s, want %s", got, want)
	}

	q = get(b)
	if got, want := q.Get("cursor"), strconv.FormatInt(cursor-rewindSwitchURL.Microseconds(), 10); got != want {
		t.Fatalf("switch cursor = %s, want %s", got, want)
	}
	if q.Get("compress") != "false" {
		t.Fatal("existing query parameters were dropped")
	}

	// After switching, the first event may move the cursor back once; after
	// that it only advances.
	c.handle([]byte(`{"time_us":` + strconv.FormatInt(cursor-10_000_000, 10) + `}`))
	if c.cursor != cursor-10_000_000 {
		t.Fatalf("cursor after switch = %d", c.cursor)
	}
	c.handle([]byte(`{"time_us":` + strconv.FormatInt(cursor-20_000_000, 10) + `}`))
	if c.cursor != cursor-10_000_000 {
		t.Fatalf("cursor moved back on a replayed event: %d", c.cursor)
	}
}

func TestNoCursorOnFirstStart(t *testing.T) {
	c := NewClient([]string{"wss://a.example/subscribe"}, nil, func(*Event) {})
	u, _ := url.Parse(c.buildURL("wss://a.example/subscribe"))
	if u.Query().Has("cursor") {
		t.Fatal("cursor sent with no saved position")
	}
}
