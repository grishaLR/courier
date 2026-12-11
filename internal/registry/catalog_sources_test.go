package registry

import (
	"context"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/media"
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
	t.Cleanup(func() { SetCatalog(nil); classifier.SetKinds(nil) })
	classifier.SetKinds(SourceKinds())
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
		if classifier.KindFor(s) == classifier.Generic {
			t.Errorf("%s: no notification type for %s (name it in the app's kinds)", s, collection)
		}
	}
	// A kind must be a type Courier shows, for a source its app reads.
	for _, app := range apps {
		for src, kind := range app.Kinds {
			if !classifier.NotificationType(kind).Known() {
				t.Errorf("%s: kind %q for %s is no notification type", app.AppName, kind, src)
			}
			found := false
			for _, own := range app.SpacedustSources {
				found = found || own == src
			}
			if !found {
				t.Errorf("%s: kind for %s, which isn't one of its sources", app.AppName, src)
			}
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

// An app's extra namespace is the same app: one entry, one on/off switch.
func TestExtraPrefixesAreTheSameApp(t *testing.T) {
	SetCatalog([]CatalogApp{
		{CollectionPrefix: "sh.tangled", AppName: "Tangled", ExtraPrefixes: []string{"org.tangled"}},
		{CollectionPrefix: "org.other", AppName: "Other", ExtraPrefixes: []string{"sh.tangled"}}, // can't take it
	})
	t.Cleanup(func() { SetCatalog(nil) })
	m := CatalogByCollection()
	if app := MatchApp("org.tangled.feed.comment", m); app == nil || app.CollectionPrefix != "sh.tangled" {
		t.Fatalf("org.tangled → %+v", app)
	}
	if app := MatchApp("sh.tangled.feed.star", m); app == nil || app.AppName != "Tangled" {
		t.Fatalf("sh.tangled → %+v", app)
	}

	reg := New(redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()}))
	ctx := context.Background()
	if err := reg.SetAppPreferences(ctx, "did:plc:me", map[string]bool{"sh.tangled": false}); err != nil {
		t.Fatal(err)
	}
	if reg.IsAppEnabled(ctx, "did:plc:me", "org.tangled.graph.follow") {
		t.Fatal("Tangled is off, but its org.tangled records still notify")
	}
}

// Every mediaVia in the catalog parses, and belongs to its app.
func TestCatalogMediaViaIsWellFormed(t *testing.T) {
	apps, err := LoadCatalogFromFile("../../web/public/app_catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, app := range apps {
		for col, via := range app.MediaVia {
			n++
			if !strings.HasPrefix(col, app.CollectionPrefix+".") {
				t.Errorf("%s: %s isn't one of its collections", app.AppName, col)
			}
			if _, err := media.ParseVia(via); err != nil {
				t.Errorf("%s: %v", app.AppName, err)
			}
		}
	}
	if n == 0 {
		t.Fatal("no mediaVia (Grain galleries need one)")
	}
}
