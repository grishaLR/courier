package registry

import (
	"strings"
	"testing"

	"github.com/grishalr/courier-social/internal/classifier"
)

// Every link source the catalog subscribes to must be a notification
// Courier knows how to show: a wrong collection name (an app renamed its
// lexicon) would otherwise arrive as a generic "interacted with" or never.
func TestCatalogSourcesAreKnownKinds(t *testing.T) {
	apps, err := LoadCatalogFromFile("../../web/public/app_catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	SetCatalog(apps)
	sources := SpacedustSources()
	if len(sources) == 0 {
		t.Fatal("no sources")
	}
	for _, s := range sources {
		collection, path, ok := strings.Cut(s, ":")
		if !ok || path == "" || strings.HasPrefix(path, ".") {
			t.Errorf("%q: want collection:path", s)
			continue
		}
		if strings.HasPrefix(collection, "app.bsky.") {
			continue // classified by path
		}
		if classifier.InferType(collection) == classifier.Generic {
			t.Errorf("%s: no notification type for %s", s, collection)
		}
	}
}

// Sources keyed by record key reach the firehose classifier but never
// Spacedust or catch-up, which only see links inside records.
func TestRecordKeySourcesStayOffSpacedust(t *testing.T) {
	SetCatalog([]CatalogApp{{CollectionPrefix: "org.tangled", SpacedustSources: []string{
		"org.tangled.graph.follow:$rkey", "org.tangled.feed.comment:subject.uri",
	}}})
	t.Cleanup(func() { SetCatalog(nil) })
	if got := NotificationSources(); len(got) != 2 {
		t.Fatalf("notification sources: %v", got)
	}
	if got := SpacedustSources(); len(got) != 1 || got[0] != "org.tangled.feed.comment:subject.uri" {
		t.Fatalf("spacedust sources: %v", got)
	}
	if got := NonBskyNotificationCollections(); len(got) != 2 {
		t.Fatalf("firehose collections: %v", got) // the follow collection is still subscribed
	}
}
