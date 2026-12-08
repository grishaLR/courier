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
