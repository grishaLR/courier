package main

import (
	"testing"

	"github.com/grishalr/courier-social/internal/classifier"
)

func TestBatchKey(t *testing.T) {
	post := "at://did:plc:me/app.bsky.feed.post/1"
	like := &EnrichedNotification{Type: classifier.Like, SubjectURI: post}
	repost := &EnrichedNotification{Type: classifier.Repost, SubjectURI: post}
	if batchKey(like) == "" || batchKey(like) != batchKey(repost) {
		t.Error("likes and reposts of one post should batch together")
	}
	if batchKey(&EnrichedNotification{Type: classifier.Like}) != "" {
		t.Error("a like with no subject should push on its own")
	}
	bsky := &EnrichedNotification{Type: classifier.Follow, Collection: "app.bsky.graph.follow"}
	tangled := &EnrichedNotification{Type: classifier.Follow, Collection: "sh.tangled.graph.follow"}
	if batchKey(bsky) == "" || batchKey(bsky) == batchKey(tangled) {
		t.Error("follows batch per app")
	}
	for _, typ := range []classifier.NotificationType{classifier.Reply, classifier.Mention, classifier.Quote, classifier.Thread, classifier.Issue} {
		if batchKey(&EnrichedNotification{Type: typ, SubjectURI: post}) != "" {
			t.Errorf("%s should push on its own", typ)
		}
	}
}

func TestBatchUpdateText(t *testing.T) {
	e := &EnrichedNotification{Type: classifier.Like, FromName: "Alice", SubjectURI: "at://did:plc:me/app.bsky.feed.post/1", SubjectText: "hello", Count: 3}
	_, body := formatPush(e)
	got := withBatchExtras(body, e.Type, e.Count, map[string]int{"like": 3, "repost": 1})
	if want := "Alice and 2 others\nliked your post · 1 repost\nhello"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// One like and one repost: the like's line stays whole.
	one := &EnrichedNotification{Type: classifier.Like, FromName: "Alice", SubjectURI: "at://did:plc:me/app.bsky.feed.post/1", SubjectText: "hello", Count: 1}
	_, body = formatPush(one)
	if got := withBatchExtras(body, one.Type, 1, map[string]int{"like": 1, "repost": 1}); got != "Alice liked your post\n1 repost\nhello" {
		t.Errorf("one like: %q", got)
	}
	if got := withBatchExtras("x", classifier.Like, 2, map[string]int{"like": 2}); got != "x" {
		t.Errorf("nothing else in the batch: %q", got)
	}
	f := &EnrichedNotification{Type: classifier.Follow, FromName: "Bob", Count: 4}
	if _, body := formatPush(f); body != "Bob and 3 others\nfollowed you" {
		t.Errorf("follows update: %q", body)
	}
	long := &EnrichedNotification{Type: classifier.Like, FromName: "Courier - Universal Notifications for ATProto", SubjectURI: "at://did:plc:me/app.bsky.feed.post/1", Count: 2}
	if _, body := formatPush(long); body != "Courier - Universal… and 1 other\nliked your post" {
		t.Errorf("long name: %q", body)
	}
}
