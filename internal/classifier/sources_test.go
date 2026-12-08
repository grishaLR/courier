package classifier

import (
	"encoding/json"
	"testing"

	"github.com/grishalr/courier-social/internal/jetstream"
)

func withSources(t *testing.T, list ...string) {
	t.Helper()
	SetSources(list)
	t.Cleanup(func() { SetSources(nil) })
}

func commitKeyed(author, collection, rkey, record string) *jetstream.Event {
	e := commit(author, collection, record)
	e.Commit.RKey = rkey
	return e
}

// Other apps' records match on the catalog's paths, the same ones Spacedust
// uses, in the shapes their records really have.
func TestOtherAppsMatchOnSourcePaths(t *testing.T) {
	withSources(t,
		"sh.tangled.graph.follow:subject",
		"sh.tangled.feed.comment:subject.uri",
		"sh.tangled.feed.comment:replyTo.uri",
		"org.tangled.graph.follow:$rkey",
		"community.lexicon.calendar.unspecced.invite:invitee",
		"sh.tangled.repo.collaborator:subject",
		"x.test.post:facets.features.did",
	)
	issue := "at://" + alice + "/sh.tangled.repo.issue/3mabc"
	comment := "at://" + alice + "/sh.tangled.feed.comment/3mdef"
	for _, tc := range []struct {
		name    string
		event   *jetstream.Event
		typ     NotificationType
		subject string
	}{
		{"follow by DID", commit(bob, "sh.tangled.graph.follow", `{"subject":"`+alice+`","createdAt":"2026-12-01T00:00:00Z"}`), Follow, ""},
		{"comment on their issue", commit(bob, "sh.tangled.feed.comment", `{"body":"lgtm","subject":{"uri":"`+issue+`","cid":"bafy"}}`), Reply, issue},
		{"reply to their comment", commit(bob, "sh.tangled.feed.comment", `{"body":"+1","subject":{"uri":"at://`+carol+`/sh.tangled.repo.issue/1"},"replyTo":{"uri":"`+comment+`"}}`), Reply, comment},
		{"follow keyed by DID", commitKeyed(bob, "org.tangled.graph.follow", alice, `{"createdAt":"2026-10-19T23:36:32Z"}`), Follow, ""},
		{"event invite", commit(bob, "community.lexicon.calendar.unspecced.invite", `{"invitee":"`+alice+`","subject":{"uri":"at://`+bob+`/community.lexicon.calendar.event/1"}}`), Invite, ""},
		{"collaborator", commit(bob, "sh.tangled.repo.collaborator", `{"subject":"`+alice+`","repoDid":"did:plc:repo"}`), Invite, ""},
		{"inside an array", commit(bob, "x.test.post", `{"facets":[{"features":[{"did":"`+carol+`"},{"did":"`+alice+`"}]}]}`), Generic, ""},
	} {
		n := Classify(tc.event, alice)
		if n == nil || n.Type != tc.typ || n.SubjectURI != tc.subject {
			t.Errorf("%s: %+v", tc.name, n)
		}
	}

	for _, tc := range []struct {
		name  string
		event *jetstream.Event
	}{
		{"someone else followed", commit(bob, "sh.tangled.graph.follow", `{"subject":"`+carol+`"}`)},
		{"follow keyed by someone else", commitKeyed(bob, "org.tangled.graph.follow", carol, `{}`)},
		// Their URI in a field that isn't a source (e.g. a label or a fork's
		// origin) isn't about them.
		{"their URI elsewhere", commit(bob, "sh.tangled.feed.comment", `{"subject":{"uri":"at://`+carol+`/sh.tangled.repo.issue/1"},"labels":["`+issue+`"]}`)},
		{"their own write", commit(alice, "sh.tangled.graph.follow", `{"subject":"`+alice+`"}`)},
		{"not JSON", commit(bob, "sh.tangled.graph.follow", `not json`)},
	} {
		if n := Classify(tc.event, alice); n != nil {
			t.Errorf("%s: %+v", tc.name, n)
		}
	}
}

// Collections the catalog has no paths for (blog subscriptions, documents)
// still match any URI of theirs.
func TestCollectionsWithoutPathsStillMatchURIs(t *testing.T) {
	withSources(t, "sh.tangled.graph.follow:subject")
	rec, _ := json.Marshal(map[string]any{"publication": "at://" + alice + "/site.standard.publication/1"})
	n := Classify(commit(bob, "site.standard.graph.subscription", string(rec)), alice)
	if n == nil || n.Type != Subscription {
		t.Fatalf("%+v", n)
	}
}

// Dispatch finds the person a follow is keyed by, not only the DIDs inside
// the record: an org.tangled follow has none inside.
func TestClassifyWatchedFindsRecordKeyedPeople(t *testing.T) {
	withSources(t, "org.tangled.graph.follow:$rkey")
	watched := func(did string) bool { return did == alice }
	got := ClassifyWatched(commitKeyed(bob, "org.tangled.graph.follow", alice, `{"createdAt":"2026-10-19T23:36:32Z"}`), watched)
	if len(got) != 1 || got[0].ForDID != alice || got[0].Type != Follow {
		t.Fatalf("%+v", got)
	}
	// A record key that happens to be a DID, in a collection not keyed by
	// person, isn't a follow of them.
	if got := ClassifyWatched(commitKeyed(bob, "x.other.thing", alice, `{}`), watched); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

// A star naming a Tangled repo by its own DID reaches the repo's owner,
// about the repo; the owner starring their own repo doesn't.
func TestClassifyForRoutesAliasesToOwner(t *testing.T) {
	const repoDID = "did:plc:repo0000000000000000000"
	const repoRec = "at://" + alice + "/sh.tangled.repo/courier"
	withSources(t, "sh.tangled.feed.star:subject.did", "org.tangled.feed.star:subject.identity")
	route := func(did string) (string, string, bool) {
		switch did {
		case alice:
			return alice, "", true
		case repoDID:
			return alice, repoRec, true
		}
		return "", "", false
	}
	for _, c := range []struct{ col, rec string }{
		{"sh.tangled.feed.star", `{"subject":{"did":"` + repoDID + `"}}`},
		{"org.tangled.feed.star", `{"subject":{"identity":"` + repoDID + `"}}`},
	} {
		got := ClassifyFor(commit(bob, c.col, c.rec), route)
		if len(got) != 1 || got[0].ForDID != alice || got[0].SubjectURI != repoRec {
			t.Fatalf("%s: %+v", c.col, got)
		}
		if got := ClassifyFor(commit(alice, c.col, c.rec), route); len(got) != 0 {
			t.Fatalf("%s: own star notified: %+v", c.col, got)
		}
	}
	// Someone else's repo DID is no one's here.
	if got := ClassifyFor(commit(bob, "sh.tangled.feed.star", `{"subject":{"did":"did:plc:other000000000000000000"}}`), route); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
	// Naming both the owner and their repo notifies once.
	got := ClassifyFor(commit(bob, "sh.tangled.feed.star", `{"subject":{"did":"`+repoDID+`"},"x":"`+alice+`"}`), route)
	if len(got) != 1 {
		t.Fatalf("%+v", got)
	}
}
