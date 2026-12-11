package registry

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// Settings saved for apps since taken out of the catalog still count: an
// app switched off stays off, and a sub-app now under its parent keeps its
// own switch. The parent's switch still covers the rest of it.
func TestSettingsForRemovedApps(t *testing.T) {
	SetCatalog([]CatalogApp{
		{CollectionPrefix: "community.blacksky", AppName: "Blacksky"},
		{CollectionPrefix: "app.bsky", AppName: "Bluesky", AppURL: "https://bsky.app"},
		{CollectionPrefix: "app.graysky", AppName: "Graysky", AppURL: "https://graysky.app", AlternativeFor: "app.bsky"},
	})
	t.Cleanup(func() { SetCatalog(nil) })
	reg := New(redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()}))
	ctx := context.Background()
	if err := reg.SetAppPreferences(ctx, "did:plc:me", map[string]bool{
		"com.whtwnd":                 false, // removed
		"community.blacksky.staging": false, // removed, now under Blacksky
		"community.blacksky":         true,
	}); err != nil {
		t.Fatal(err)
	}
	for collection, want := range map[string]bool{
		"com.whtwnd.blog.entry":                    false,
		"community.blacksky.staging.assembly.vote": false,
		"community.blacksky.assembly.vote":         true,
		"community.blackskyish.thing":              true, // not under it
		"fm.unknown.like":                          true,
	} {
		if got := reg.IsAppEnabled(ctx, "did:plc:me", collection); got != want {
			t.Errorf("%s: %v, want %v", collection, got, want)
		}
	}

	// A preferred client taken out of the catalog is forgotten.
	if err := reg.SetPreferredApps(ctx, "did:plc:me", map[string]string{"app.bsky": "https://deck.blue"}); err != nil {
		t.Fatal(err)
	}
	if got := reg.GetPreferredAppURL(ctx, "did:plc:me", "app.bsky.feed.like"); got != "" {
		t.Errorf("removed client still preferred: %q", got)
	}
	if err := reg.SetPreferredApps(ctx, "did:plc:me", map[string]string{"app.bsky": "https://graysky.app"}); err != nil {
		t.Fatal(err)
	}
	if got := reg.GetPreferredAppURL(ctx, "did:plc:me", "app.bsky.feed.like"); got != "https://graysky.app" {
		t.Errorf("preferred client: %q", got)
	}
}

// An app owns its prefix over an alternative client filed under the same
// one, whichever comes first in the file.
func TestAppOwnsItsPrefixOverAnAlternative(t *testing.T) {
	SetCatalog([]CatalogApp{
		{CollectionPrefix: "app.bsky", AppName: "SkyFeed", AlternativeFor: "app.bsky"},
		{CollectionPrefix: "app.bsky", AppName: "Bluesky"},
	})
	t.Cleanup(func() { SetCatalog(nil) })
	if app := MatchApp("app.bsky.feed.like", CatalogByCollection()); app == nil || app.AppName != "Bluesky" {
		t.Fatalf("app.bsky → %+v", app)
	}
}

// An app that's off by default stays off until switched on, and who
// switched it on is listed for it.
func TestDefaultOffApps(t *testing.T) {
	SetCatalog([]CatalogApp{{CollectionPrefix: "io.zzstoatzz.status", AppName: "status", DefaultOff: true}})
	t.Cleanup(func() { SetCatalog(nil) })
	reg := New(redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()}))
	ctx := context.Background()
	const c = "io.zzstoatzz.status.record"
	if reg.IsAppEnabled(ctx, "did:plc:me", c) {
		t.Fatal("on without a setting")
	}
	if err := reg.SetAppPreferences(ctx, "did:plc:me", map[string]bool{"io.zzstoatzz.status": true}); err != nil {
		t.Fatal(err)
	}
	if on, _ := reg.SwitchedOn(ctx, "io.zzstoatzz.status"); !reg.IsAppEnabled(ctx, "did:plc:me", c) || len(on) != 1 {
		t.Fatalf("switched on: %v", on)
	}
	if err := reg.SetAppPreferences(ctx, "did:plc:me", map[string]bool{"io.zzstoatzz.status": false}); err != nil {
		t.Fatal(err)
	}
	if on, _ := reg.SwitchedOn(ctx, "io.zzstoatzz.status"); reg.IsAppEnabled(ctx, "did:plc:me", c) || len(on) != 0 {
		t.Fatalf("switched off: %v", on)
	}
	// Deleting the account takes it off the list.
	if err := reg.SetAppPreferences(ctx, "did:plc:me", map[string]bool{"io.zzstoatzz.status": true}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Unregister(ctx, "did:plc:me"); err != nil {
		t.Fatal(err)
	}
	if on, _ := reg.SwitchedOn(ctx, "io.zzstoatzz.status"); len(on) != 0 {
		t.Fatalf("still listed after deletion: %v", on)
	}
}
