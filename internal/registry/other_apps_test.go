package registry

import (
	"context"
	"testing"
)

func otherAppsCatalog(t *testing.T) {
	SetCatalog([]CatalogApp{
		{CollectionPrefix: "community.lexicon.calendar", AppName: "Atmo"},
		{CollectionPrefix: "social.grain", AppName: "Grain"},
		{CollectionPrefix: "app.status", AppName: "Status", DefaultOff: true},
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
