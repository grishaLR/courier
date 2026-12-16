package registry

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func otherAppsCatalog(t *testing.T) {
	SetCatalog([]CatalogApp{
		{CollectionPrefix: "community.lexicon.calendar", AppName: "Atmo"},
		{CollectionPrefix: "social.grain", AppName: "Grain"},
		{CollectionPrefix: "app.status", AppName: "Status", DefaultOff: true},
		{CollectionPrefix: "sh.weaver", AppName: "Weaver"},
		{CollectionPrefix: "sh.weaver.alpha", AppName: "Weaver"},
	})
	t.Cleanup(func() { SetCatalog(nil) })
}

func TestNamespace(t *testing.T) {
	for in, want := range map[string]string{
		"com.example.thing.like": "com.example",
		"com.example.like":       "com.example",
		"com.example":            "",
		"":                       "",
	} {
		if got := Namespace(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

// The switch for apps outside the catalog covers only them, and an app's
// own switch wins over it. Switching one off silences only that app, not a
// catalog app under the same namespace.
func TestOtherAppsSwitch(t *testing.T) {
	otherAppsCatalog(t)
	cases := []struct {
		name       string
		prefs      map[string]bool
		collection string
		want       bool
	}{
		{"unknown app, nothing set", nil, "com.example.like", true},
		{"unknown app, all off", map[string]bool{OtherAppsPref: false}, "com.example.like", false},
		{"unknown app on by itself, all off", map[string]bool{OtherAppsPref: false, "com.example": true}, "com.example.like", true},
		{"unknown app off by itself", map[string]bool{"com.example": false}, "com.example.like", false},
		{"another unknown app", map[string]bool{"com.example": false}, "org.other.like", true},
		{"catalog app, all off", map[string]bool{OtherAppsPref: false}, "social.grain.favorite", true},
		{"catalog app off", map[string]bool{OtherAppsPref: true, "social.grain": false}, "social.grain.favorite", false},
		{"catalog app off by default", map[string]bool{OtherAppsPref: true}, "app.status.record", false},
		{"namespace off, catalog app under it", map[string]bool{"community.lexicon": false}, "community.lexicon.calendar.rsvp", true},
		{"namespace off, the rest of it", map[string]bool{"community.lexicon": false}, "community.lexicon.other.like", false},
		{"old setting longer than the catalog app", map[string]bool{"social.grain.photo": false}, "social.grain.photo.like", false},
		{"catalog parent off, a catalog app under it", map[string]bool{"sh.weaver": false}, "sh.weaver.alpha.like", false},
		{"catalog parent off, its own app back on", map[string]bool{"sh.weaver": false, "sh.weaver.alpha": true}, "sh.weaver.alpha.like", true},
	}
	for _, c := range cases {
		if got := enabledIn(c.prefs, c.collection); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestOtherAppsAreListed(t *testing.T) {
	otherAppsCatalog(t)
	r := testRegistry(t)
	ctx := context.Background()
	did := "did:plc:me"
	r.NoteOtherApp(ctx, did, "com.example.thing.like")
	r.NoteOtherApp(ctx, did, "social.grain.favorite") // in the catalog: not listed
	r.NoteOtherApp(ctx, did, "org.other.post")
	r.NoteOtherApp(ctx, did, "com.example.thing.reply") // the same app again
	if err := r.SetAppPreferences(ctx, did, map[string]bool{OtherAppsPref: false, "org.other": true}); err != nil {
		t.Fatal(err)
	}
	apps, allOn, err := r.OtherApps(ctx, did)
	if err != nil {
		t.Fatal(err)
	}
	if allOn {
		t.Error("all on")
	}
	if len(apps) != 2 {
		t.Fatalf("apps: %+v", apps)
	}
	got := map[string]bool{}
	for _, a := range apps {
		got[a.Namespace] = a.Enabled
	}
	if got["com.example"] || !got["org.other"] {
		t.Fatalf("switches: %v", got)
	}
}

// Newest first, at most maxOtherApps, and an app since added to the
// catalog drops out (its switch is in the catalog's list).
func TestOtherAppsOrderAndLimit(t *testing.T) {
	otherAppsCatalog(t)
	r := testRegistry(t)
	ctx := context.Background()
	did := "did:plc:me"
	clock := time.Unix(1_700_000_000, 0)
	otherAppsNow = func() time.Time { return clock }
	t.Cleanup(func() { otherAppsNow = time.Now })
	for i := 0; i < maxOtherApps+5; i++ {
		clock = clock.Add(time.Minute)
		r.NoteOtherApp(ctx, did, fmt.Sprintf("org.app%02d.like", i))
	}
	apps, _, err := r.OtherApps(ctx, did)
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != maxOtherApps {
		t.Fatalf("%d apps kept", len(apps))
	}
	if apps[0].Namespace != fmt.Sprintf("org.app%02d", maxOtherApps+4) || apps[len(apps)-1].Namespace != "org.app05" {
		t.Fatalf("order: first %s, last %s", apps[0].Namespace, apps[len(apps)-1].Namespace)
	}

	SetCatalog(append(CatalogAll(), CatalogApp{CollectionPrefix: "org.app10", AppName: "Now listed"}))
	apps, _, _ = r.OtherApps(ctx, did)
	for _, a := range apps {
		if a.Namespace == "org.app10" {
			t.Fatal("an app added to the catalog is still listed")
		}
	}
}
