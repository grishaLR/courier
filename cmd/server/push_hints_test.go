package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/grishalr/courier-social/internal/classifier"
)

func TestStale(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	rec := func(field, ts string) json.RawMessage {
		b, _ := json.Marshal(map[string]string{field: ts})
		return b
	}
	cases := []struct {
		name   string
		record json.RawMessage
		want   bool
	}{
		{"fresh", rec("createdAt", "2026-12-06T11:50:00.000Z"), false},
		{"old", rec("createdAt", "2026-12-06T10:00:00Z"), true},
		{"old document", rec("publishedAt", "2025-01-01T00:00:00Z"), true},
		{"no time", rec("text", "hi"), false},
		{"unparseable", rec("createdAt", "yesterday"), false},
		{"no record", nil, false},
	}
	for _, c := range cases {
		if got := stale(&classifier.Notification{Record: c.record}, now); got != c.want {
			t.Errorf("%s: stale = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestArchival(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	rec := func(field, ts string) json.RawMessage {
		b, _ := json.Marshal(map[string]string{field: ts})
		return b
	}
	cases := []struct {
		name   string
		record json.RawMessage
		want   bool
	}{
		{"an hour old: kept, not pushed", rec("createdAt", "2026-12-06T11:00:00Z"), false},
		{"imported 2007 post", rec("publishedAt", "2007-07-02T00:00:00Z"), true},
		{"two days old", rec("createdAt", "2026-12-04T11:00:00Z"), true},
		{"no time", rec("text", "hi"), false},
		{"no record", nil, false},
	}
	for _, c := range cases {
		if got := archival(&classifier.Notification{Record: c.record}, now); got != c.want {
			t.Errorf("%s: archival = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestSummaryText(t *testing.T) {
	cases := []struct {
		held    int
		handle  string
		several bool
		want    string
	}{
		{1, "me.test", false, "1 more notification in your inbox"},
		{7, "me.test", false, "7 more notifications in your inbox"},
		{7, "alt.test", true, "7 more notifications for @alt.test"},
		{7, "", true, "7 more notifications in your inbox"},
	}
	for _, c := range cases {
		if got := summaryText(c.held, c.handle, c.several); got != c.want {
			t.Errorf("summaryText(%d, %q, %v) = %q, want %q", c.held, c.handle, c.several, got, c.want)
		}
	}
}

func TestQuietPush(t *testing.T) {
	for _, typ := range []classifier.NotificationType{classifier.Like, classifier.Follow, classifier.Repost} {
		if !quietPush(typ) {
			t.Errorf("%s should be quiet", typ)
		}
	}
	for _, typ := range []classifier.NotificationType{classifier.Reply, classifier.Mention, classifier.Quote, classifier.Generic, classifier.BlogPost} {
		if quietPush(typ) {
			t.Errorf("%s should interrupt", typ)
		}
	}
}

func TestPushThread(t *testing.T) {
	if got := pushThread(&EnrichedNotification{SubjectURI: "at://did:plc:a/app.bsky.feed.post/1", Type: classifier.Like}); got != "at://did:plc:a/app.bsky.feed.post/1" {
		t.Errorf("thread = %q", got)
	}
	if got := pushThread(&EnrichedNotification{Type: classifier.Follow, Collection: "app.bsky.graph.follow"}); got != "follow:app.bsky.graph.follow" {
		t.Errorf("thread = %q", got)
	}
}
