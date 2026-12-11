package resolver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

// recordsServer plays Slingshot holding the given records, by collection.
func recordsServer(t *testing.T, records map[string]any) *Resolver {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/xrpc/com.bad-example.identity.resolveMiniDoc":
			json.NewEncoder(w).Encode(map[string]string{"did": r.URL.Query().Get("identifier"), "handle": "alice.test"})
		case "/xrpc/com.atproto.repo.getRecord":
			v, ok := records[r.URL.Query().Get("collection")]
			if !ok {
				w.WriteHeader(400)
				w.Write([]byte(`{"error":"RecordNotFound"}`))
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"value": v})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	mr := miniredis.RunT(t)
	r := New(redis.NewClient(&redis.Options{Addr: mr.Addr()}), svc.New(svc.Config{HTTP: srv.Client()}))
	r.SlingshotURL = srv.URL
	r.plcURL = srv.URL + "/plc"
	return r
}

// Leaflet, pckt and status records read as their own words and open where
// the app shows them.
func TestPublishingTextAndLinks(t *testing.T) {
	ctx := context.Background()
	r := recordsServer(t, map[string]any{
		// The reply is a post of its own; its words are there.
		"pub.leaflet.interactions.reply": map[string]any{"subject": "at://did:plc:me/pub.leaflet.document/3ma", "document": "at://did:plc:them/pub.leaflet.document/3mreply"},
		"pub.leaflet.document": map[string]any{"title": "Re: thread viewer", "pages": []any{map[string]any{"blocks": []any{
			map[string]any{"block": map[string]any{"plaintext": "Love this."}}}}}},
		"pub.leaflet.graph.subscription": map[string]any{"publication": "at://did:plc:me/pub.leaflet.publication/3lp"},
		"pub.leaflet.publication":        map[string]any{"name": "Leaflet Lab Notes"},
	})
	text := func(collection, record string) string {
		return r.RecordText(ctx, collection, json.RawMessage(record))
	}
	for _, tc := range []struct{ name, got, want string }{
		{"leaflet reply", text("pub.leaflet.interactions.reply", `{"subject":"at://did:plc:me/pub.leaflet.document/3ma","document":"at://did:plc:them/pub.leaflet.document/3mreply"}`), "Love this."},
		{"leaflet comment", text("pub.leaflet.comment", `{"plaintext":"Awesome!!","subject":"at://did:plc:me/pub.leaflet.document/3ma"}`), "Awesome!!"},
		{"leaflet subscription", text("pub.leaflet.graph.subscription", `{"publication":"at://did:plc:me/pub.leaflet.publication/3lp"}`), "Leaflet Lab Notes"},
		{"pckt note", text("blog.pckt.mini.post", `{"subject":"at://did:plc:me/site.standard.document/3m","text":"check out the Clicks Communicator"}`), "check out the Clicks Communicator"},
		{"status", text(StatusCollection, `{"emoji":"🌱","text":"repotting","createdAt":"2026-12-10T22:50:46.375Z"}`), "🌱 repotting"},
		{"status, custom emoji", text(StatusCollection, `{"emoji":"custom:bufo-vibe-dance","text":"feeling loose"}`), "feeling loose"},
		{"status, custom emoji alone", text(StatusCollection, `{"emoji":"custom:bufo-vibe-dance"}`), "bufo vibe dance"},

		{"leaflet reply opens itself", r.ResolveDeepLink(ctx, "at://did:plc:them/pub.leaflet.interactions.reply/3mr"), "https://leaflet.pub/p/did:plc:them/3mreply"},
		{"leaflet post", r.ResolveDeepLink(ctx, "at://did:plc:them/pub.leaflet.document/3md"), "https://leaflet.pub/p/did:plc:them/3md"},
		{"leaflet subscriber opens the publication", r.ResolveDeepLink(ctx, "at://did:plc:them/pub.leaflet.graph.subscription/3ms"), "https://leaflet.pub/lish/did:plc:me/3lp"},
		{"pckt note", r.ResolveDeepLink(ctx, "at://did:plc:them/blog.pckt.mini.post/3mx4ga46abnvp"), "https://pckt.blog/n/did:plc:them/3mx4ga46abnvp"},
		{"status", r.ResolveDeepLink(ctx, "at://did:plc:them/"+StatusCollection+"/3n4e7i3nufs2h"), "https://status.zzstoatzz.io/status/did:plc:them/3n4e7i3nufs2h"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, tc.got, tc.want)
		}
	}
}

func TestStatusEmojiImage(t *testing.T) {
	for emoji, want := range map[string]string{
		"custom:bufo-vibe-dance": "https://find-bufo.com/e/bufo-vibe-dance.png",
		"custom:pack/a b":        "https://find-bufo.com/e/pack/a%20b.png",
		"🌱":                      "",
		"custom:":                "",
	} {
		if got := StatusEmojiImage(emoji); got != want {
			t.Errorf("%q: %q, want %q", emoji, got, want)
		}
	}
}
