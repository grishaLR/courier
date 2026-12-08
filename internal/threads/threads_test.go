package threads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

var ctx = context.Background()

func setup(t *testing.T) (*Store, *miniredis.Miniredis, *time.Time) {
	t.Helper()
	mr := miniredis.RunT(t)
	s := New(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	return s, mr, &now
}

func root(i int) string { return fmt.Sprintf("at://did:plc:a/app.bsky.feed.post/r%d", i) }

func TestFollowSilenceAndCleanup(t *testing.T) {
	s, _, _ := setup(t)
	r := root(1)
	if added, err := s.Follow(ctx, "did:plc:me", r, r, Manual, "hello"); err != nil || !added {
		t.Fatal(added, err)
	}
	// A second anchor in the same thread.
	s.Follow(ctx, "did:plc:me", r, r+"x", Replied, "")
	f, _ := s.Get(ctx, "did:plc:me", r)
	if f == nil || len(f.Anchors) != 2 || f.How != Manual || f.Title != "hello" {
		t.Fatalf("%+v", f)
	}
	s.Follow(ctx, "did:plc:you", r, r, Manual, "")
	if roots, _ := s.Roots(ctx); len(roots) != 1 {
		t.Fatalf("roots %v", roots)
	}
	if err := s.Silence(ctx, "did:plc:me", r); err != nil {
		t.Fatal(err)
	}
	if f, _ := s.Get(ctx, "did:plc:me", r); f != nil {
		t.Fatal("still followed")
	}
	// Someone else still follows it: the root stays watched.
	if roots, _ := s.Roots(ctx); len(roots) != 1 {
		t.Fatalf("roots %v", roots)
	}
	// Silenced: auto-follow doesn't bring it back; following by hand does.
	if added, _ := s.Follow(ctx, "did:plc:me", r, r, Replied, ""); added {
		t.Fatal("auto-follow re-added a silenced thread")
	}
	if added, _ := s.Follow(ctx, "did:plc:me", r, r, Manual, ""); !added {
		t.Fatal("manual follow refused")
	}
	if silenced, _ := s.Silenced(ctx, "did:plc:me", r); silenced {
		t.Fatal("still silenced after following by hand")
	}
	s.Unfollow(ctx, "did:plc:me", r)
	s.Unfollow(ctx, "did:plc:you", r)
	if roots, _ := s.Roots(ctx); len(roots) != 0 {
		t.Fatalf("root kept with no followers: %v", roots)
	}
}

func TestCap(t *testing.T) {
	s, _, now := setup(t)
	for i := 0; i < Max; i++ {
		how := Manual
		if i == 3 || i == 7 {
			how = Started
		}
		*now = now.Add(time.Minute)
		if _, err := s.Follow(ctx, "did:plc:me", root(i), root(i), how, ""); err != nil {
			t.Fatal(i, err)
		}
	}
	if _, err := s.Follow(ctx, "did:plc:me", root(100), root(100), Manual, ""); !errors.Is(err, ErrFull) {
		t.Fatalf("manual at the cap: %v", err)
	}
	// Automatic: the quietest automatic follow (3) makes room.
	if added, err := s.Follow(ctx, "did:plc:me", root(101), root(101), Replied, ""); err != nil || !added {
		t.Fatal(added, err)
	}
	if f, _ := s.Get(ctx, "did:plc:me", root(3)); f != nil {
		t.Fatal("quietest automatic follow kept")
	}
	if f, _ := s.Get(ctx, "did:plc:me", root(7)); f == nil {
		t.Fatal("dropped the wrong one")
	}
}

func TestSweep(t *testing.T) {
	s, _, now := setup(t)
	s.Follow(ctx, "did:plc:me", root(1), root(1), Manual, "")
	s.Follow(ctx, "did:plc:me", root(2), root(2), Manual, "")
	*now = now.Add(Quiet - time.Hour)
	s.Touch(ctx, "did:plc:me", root(2)) // a reply in the branch
	*now = now.Add(2 * time.Hour)
	if n, err := s.Sweep(ctx); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	list, _ := s.List(ctx, "did:plc:me")
	if len(list) != 1 || list[0].Root != root(2) {
		t.Fatalf("%+v", list)
	}
}

func TestSettings(t *testing.T) {
	s, _, _ := setup(t)
	if st, _ := s.GetSettings(ctx, "did:plc:me"); st.Started || st.Replied {
		t.Fatal("on by default")
	}
	s.PutSettings(ctx, "did:plc:me", Settings{Replied: true})
	if st, _ := s.GetSettings(ctx, "did:plc:me"); st.Started || !st.Replied {
		t.Fatalf("%+v", st)
	}
}

func post(uri, rootURI, parent string, mentions ...string) map[string]interface{} {
	m := map[string]interface{}{"text": "x"}
	if parent != "" {
		m["reply"] = map[string]interface{}{
			"root":   map[string]interface{}{"uri": rootURI},
			"parent": map[string]interface{}{"uri": parent},
		}
	}
	for _, d := range mentions {
		m["facets"] = []interface{}{map[string]interface{}{"features": []interface{}{
			map[string]interface{}{"$type": "app.bsky.richtext.facet#mention", "did": d}}}}
	}
	// Round-trip, as a fetched record would be.
	b, _ := json.Marshal(m)
	var out map[string]interface{}
	json.Unmarshal(b, &out)
	return out
}

// The thread: alice's root ← me ← bob ← carol ← dave, and a side branch
// root ← erin.
const (
	rootP  = "at://did:plc:alice/app.bsky.feed.post/root"
	mine   = "at://did:plc:me/app.bsky.feed.post/mine"
	bobs   = "at://did:plc:bob/app.bsky.feed.post/bob"
	carols = "at://did:plc:carol/app.bsky.feed.post/carol"
	daves  = "at://did:plc:dave/app.bsky.feed.post/dave"
	erins  = "at://did:plc:erin/app.bsky.feed.post/erin"
)

func matcher(t *testing.T) (*Matcher, *Store, *int) {
	s, mr, _ := setup(t)
	records := map[string]map[string]interface{}{
		rootP:  post(rootP, "", ""),
		mine:   post(mine, rootP, rootP),
		bobs:   post(bobs, rootP, mine),
		carols: post(carols, rootP, bobs),
		daves:  post(daves, rootP, carols),
		erins:  post(erins, rootP, rootP),
	}
	fetches := 0
	m := &Matcher{Store: s, RDB: redis.NewClient(&redis.Options{Addr: mr.Addr()}),
		Fetch: func(_ context.Context, uri string) (map[string]interface{}, error) {
			fetches++
			return records[uri], nil
		}}
	return m, s, &fetches
}

func TestMatchYourBranch(t *testing.T) {
	m, s, fetches := matcher(t)
	s.Follow(ctx, "did:plc:me", rootP, mine, Replied, "")
	read := func(uri string) Post { r, _ := m.Fetch(ctx, uri); return ReadPost(uri, r) }

	// bob answers me directly: the reply notification covers it.
	if got, _ := m.Match(ctx, read(bobs)); len(got) != 0 {
		t.Fatalf("direct reply: %v", got)
	}
	// carol answers bob, under me: notified, walking up through bob.
	*fetches = 0
	if got, _ := m.Match(ctx, read(carols)); len(got) != 1 || got[0] != "did:plc:me" {
		t.Fatalf("carol: %v", got)
	}
	// dave, deeper: bob's and carol's parents are cached by now.
	dave := read(daves)
	before := *fetches
	if got, _ := m.Match(ctx, dave); len(got) != 1 {
		t.Fatalf("dave: %v", got)
	}
	if *fetches != before {
		t.Fatalf("walked by fetching %d records; cached parents expected", *fetches-before)
	}
	// erin, another branch: not mine.
	if got, _ := m.Match(ctx, read(erins)); len(got) != 0 {
		t.Fatalf("other branch: %v", got)
	}
}

func TestMatchSkipsAndWholeThread(t *testing.T) {
	m, s, _ := matcher(t)
	// alice follows her whole thread (anchored at the root); I follow mine.
	s.Follow(ctx, "did:plc:alice", rootP, rootP, Started, "")
	s.Follow(ctx, "did:plc:me", rootP, mine, Manual, "")
	read := func(uri string) Post { r, _ := m.Fetch(ctx, uri); return ReadPost(uri, r) }
	if got, _ := m.Match(ctx, read(erins)); len(got) != 0 {
		t.Fatalf("erin answers alice directly: %v", got)
	}
	got, _ := m.Match(ctx, read(carols))
	if len(got) != 2 {
		t.Fatalf("both branches hold carol: %v", got)
	}
	// A reply that mentions me: the mention notifies me, not the thread.
	p := read(carols)
	p.Mentions = []string{"did:plc:me"}
	if got, _ := m.Match(ctx, p); len(got) != 1 || got[0] != "did:plc:alice" {
		t.Fatalf("mention: %v", got)
	}
	// My own reply notifies only alice.
	p = ReadPost("at://did:plc:me/app.bsky.feed.post/again", post("", rootP, carols))
	if got, _ := m.Match(ctx, p); len(got) != 1 || got[0] != "did:plc:alice" {
		t.Fatalf("own reply: %v", got)
	}
}

func TestMatchStopsOnLoopsAndDepth(t *testing.T) {
	s, mr, _ := setup(t)
	s.Follow(ctx, "did:plc:me", rootP, "at://did:plc:x/app.bsky.feed.post/never", Manual, "")
	fetches := 0
	m := &Matcher{Store: s, RDB: redis.NewClient(&redis.Options{Addr: mr.Addr()}),
		Fetch: func(_ context.Context, uri string) (map[string]interface{}, error) {
			fetches++
			// Every post answers another, forever (or in a loop for "loop").
			if uri == "at://did:plc:x/app.bsky.feed.post/loop" {
				return post(uri, rootP, uri), nil
			}
			return post(uri, rootP, uri+"0"), nil
		}}
	m.Match(ctx, Post{URI: "at://did:plc:y/app.bsky.feed.post/n", Author: "did:plc:y", Root: rootP, Parent: "at://did:plc:x/app.bsky.feed.post/deep"})
	if fetches > maxHops {
		t.Fatalf("%d fetches", fetches)
	}
	fetches = 0
	m.Match(ctx, Post{URI: "at://did:plc:y/app.bsky.feed.post/n2", Author: "did:plc:y", Root: rootP, Parent: "at://did:plc:x/app.bsky.feed.post/loop"})
	if fetches > 1 {
		t.Fatalf("loop: %d fetches", fetches)
	}
}

func TestBurst(t *testing.T) {
	s, mr, _ := setup(t)
	b, _ := s.Add(ctx, "did:plc:me", rootP, "row1")
	if b.N != 1 || b.PrevRow != "" || b.Summarize {
		t.Fatalf("first: %+v", b)
	}
	mr.FastForward(time.Minute)
	b, _ = s.Add(ctx, "did:plc:me", rootP, "row2")
	if b.N != 2 || b.PrevRow != "row1" || !b.Summarize || b.Wait <= 8*time.Minute || b.Wait > Window {
		t.Fatalf("second: %+v", b)
	}
	b, _ = s.Add(ctx, "did:plc:me", rootP, "row3")
	if b.N != 3 || b.PrevRow != "row2" || b.Summarize {
		t.Fatalf("third: %+v", b)
	}
	// Another thread, another person: their own windows.
	if b, _ := s.Add(ctx, "did:plc:you", rootP, "x"); b.N != 1 {
		t.Fatalf("other person: %+v", b)
	}
	window := b.Window
	mr.FastForward(Window)
	// A reply opening the next window just as this one closes doesn't
	// touch the closing window's count, which its summary reads.
	b, _ = s.Add(ctx, "did:plc:me", rootP, "row4")
	if b.N != 1 || b.PrevRow != "" || b.Window == window {
		t.Fatalf("new window: %+v", b)
	}
	if n := s.Count(ctx, "did:plc:me", rootP, window); n != 3 {
		t.Fatalf("summary count %d", n)
	}
}
