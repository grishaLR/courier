package main

import (
	"slices"
	"testing"
)

func TestStandbyCollections(t *testing.T) {
	sources := []string{
		"app.bsky.feed.like:subject.uri",
		"app.bsky.feed.post:reply.parent.uri",
		"app.bsky.feed.post:embed.record.uri", // same collection twice
		"app.bsky.graph.follow:subject",
		"sh.tangled.feed.star:subject.uri", // main Jetstream already reads it
		"bare.collection",                  // no path
	}
	main := []string{"sh.tangled.feed.star", "app.bsky.graph.block"}
	got := standbyCollections(sources, main)
	want := []string{"app.bsky.feed.like", "app.bsky.feed.post", "app.bsky.graph.follow", "bare.collection"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
