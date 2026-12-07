package main

import (
	"strings"
	"testing"

	"github.com/grishalr/courier-social/internal/classifier"
)

func TestPushNamesHowManyOthers(t *testing.T) {
	for count, want := range map[int]string{
		0:  "Alice liked your post",
		1:  "Alice liked your post",
		2:  "Alice and 1 other liked your post",
		15: "Alice and 14 others liked your post",
	} {
		_, body := formatPush(&EnrichedNotification{
			Type: classifier.Like, FromName: "Alice", Collection: "app.bsky.feed.like",
			SubjectURI: "at://did:plc:me/app.bsky.feed.post/1", Count: count,
		})
		if !strings.HasPrefix(body, want) {
			t.Errorf("count %d: %q, want %q", count, body, want)
		}
	}
	// Replies carry their own words: no count.
	if countable(classifier.Reply) || countable(classifier.Quote) || countable(classifier.Follow) {
		t.Error("replies, quotes and follows shouldn't be counted")
	}
}
