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
	got := withBatchExtras(body, e.Type, map[string]int{"like": 3, "repost": 1})
	if want := "Alice and 2 others liked your post\n1 repost\nhello"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := withBatchExtras("Alice and 1 other liked your post", classifier.Like, map[string]int{"like": 2, "repost": 2}); got != "Alice and 1 other liked your post\n2 reposts" {
		t.Errorf("no preview: %q", got)
	}
	if got := withBatchExtras("x", classifier.Like, map[string]int{"like": 2}); got != "x" {
		t.Errorf("nothing else in the batch: %q", got)
	}
	f := &EnrichedNotification{Type: classifier.Follow, FromName: "Bob", Count: 4}
	if _, body := formatPush(f); body != "Bob and 3 others followed you" {
		t.Errorf("follows update: %q", body)
	}
	long := &EnrichedNotification{Type: classifier.Like, FromName: "Courier - Universal Notifications for atproto", SubjectURI: "at://did:plc:me/app.bsky.feed.post/1", Count: 3}
	if _, body := formatPush(long); body != "Courier - Universal Not… and 2 others liked your post" {
		t.Errorf("long name: %q", body)
	}
}

func TestShortenNameKeepsEmojiWhole(t *testing.T) {
	pad := "abcdefghijklmnopqrstu" // 21
	for name, want := range map[string]string{
		pad + "xy":                          pad + "xy",  // fits
		pad + "xyz and more":                pad + "xy…", // plain cut
		pad + "🇺🇸🇫🇷 tail":                   pad + "🇺🇸…", // a flag isn't split
		pad + "x👨‍👩‍👧 tail":                 pad + "x…",  // nor a family
		pad + "x👋🏽 tail":                    pad + "x…",  // nor a skin tone
		"Courier - Universal Notifications": "Courier - Universal Not…",
		pad + "xकि tail":                    pad + "x…", // nor a Hindi vowel sign
	} {
		if got := shortenName(name, 24); got != want {
			t.Errorf("shortenName(%q) = %q, want %q", name, got, want)
		}
	}
}
