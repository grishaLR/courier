package classifier

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/grishalr/courier-social/internal/jetstream"
)

const (
	alice = "did:plc:alice000000000000000000"
	bob   = "did:plc:bob00000000000000000000"
	carol = "did:plc:carol000000000000000000"
)

func commit(author, collection, record string) *jetstream.Event {
	return &jetstream.Event{
		Did:  author,
		Kind: "commit",
		Commit: &jetstream.Commit{
			Operation:  "create",
			Collection: collection,
			RKey:       "3kxyz",
			Record:     json.RawMessage(record),
		},
	}
}

func TestReferencedDIDs(t *testing.T) {
	rec := `{"subject":"` + bob + `","reply":{"parent":{"uri":"at://` + carol + `/app.bsky.feed.post/1"}},` +
		`"facets":[{"features":[{"did":"did:web:example.com"}]}],"text":"not a did:plc:inword or xdid:plc:x"}`
	got := ReferencedDIDs(json.RawMessage(rec))
	want := []string{bob, carol, "did:web:example.com"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// Every way one watched user can notify another, including when the actor is
// watched too: Spacedust notifies in all these cases, so the standby must.
func TestClassifyWatchedBetweenCourierUsers(t *testing.T) {
	watched := func(d string) bool { return d == alice || d == bob }
	cases := []struct {
		name, collection, record string
		want                     NotificationType
	}{
		{"like", "app.bsky.feed.like", `{"subject":{"uri":"at://` + bob + `/app.bsky.feed.post/1"}}`, Like},
		{"repost", "app.bsky.feed.repost", `{"subject":{"uri":"at://` + bob + `/app.bsky.feed.post/1"}}`, Repost},
		{"follow", "app.bsky.graph.follow", `{"subject":"` + bob + `"}`, Follow},
		{"reply", "app.bsky.feed.post", `{"reply":{"parent":{"uri":"at://` + bob + `/app.bsky.feed.post/1"}}}`, Reply},
		{"quote", "app.bsky.feed.post", `{"embed":{"$type":"app.bsky.embed.record","record":{"uri":"at://` + bob + `/app.bsky.feed.post/1"}}}`, Quote},
		{"mention", "app.bsky.feed.post", `{"facets":[{"features":[{"$type":"app.bsky.richtext.facet#mention","did":"` + bob + `"}]}]}`, Mention},
		{"other app", "sh.tangled.feed.star", `{"subject":"at://` + bob + `/sh.tangled.repo/x"}`, Star},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ClassifyWatched(commit(alice, c.collection, c.record), watched)
			if len(got) != 1 || got[0].ForDID != bob || got[0].Type != c.want {
				t.Fatalf("got %+v, want one %s for bob", got, c.want)
			}
		})
	}
}

// A like or repost made through Carol's repost of Bob's post carries a via
// URI for the repost: it's for Bob, not Carol.
func TestLikeThroughRepostIsForTheAuthorOnly(t *testing.T) {
	watched := func(d string) bool { return d == bob || d == carol }
	for _, col := range []string{"app.bsky.feed.like", "app.bsky.feed.repost"} {
		rec := `{"subject":{"uri":"at://` + bob + `/app.bsky.feed.post/1","cid":"x"},` +
			`"via":{"uri":"at://` + carol + `/app.bsky.feed.repost/2","cid":"y"}}`
		got := ClassifyWatched(commit(alice, col, rec), watched)
		if len(got) != 1 || got[0].ForDID != bob {
			t.Fatalf("%s: got %+v, want one for bob only", col, got)
		}
	}
}

func TestClassifyWatchedSkipsOwnAndUnwatched(t *testing.T) {
	watched := func(d string) bool { return d == alice }
	// Alice replying to herself, and to Carol (not watched): nothing.
	for _, parent := range []string{alice, carol} {
		e := commit(alice, "app.bsky.feed.post", `{"reply":{"parent":{"uri":"at://`+parent+`/app.bsky.feed.post/1"}}}`)
		if got := ClassifyWatched(e, watched); len(got) != 0 {
			t.Fatalf("reply to %s: got %+v, want none", parent, got)
		}
	}
}

func BenchmarkClassifyWatched1000Users(b *testing.B) {
	set := map[string]bool{bob: true, alice: true} // the reply and mention both match
	for i := range 1000 {
		set[fmt.Sprintf("did:plc:user%021d", i)] = true
	}
	e := commit(carol, "app.bsky.feed.post", `{"text":"hello","reply":{"parent":{"uri":"at://`+bob+`/app.bsky.feed.post/1"},"root":{"uri":"at://`+bob+`/app.bsky.feed.post/1"}},"facets":[{"features":[{"$type":"app.bsky.richtext.facet#mention","did":"`+alice+`"}]}]}`)
	watched := func(d string) bool { return set[d] }
	for b.Loop() {
		ClassifyWatched(e, watched)
	}
}
