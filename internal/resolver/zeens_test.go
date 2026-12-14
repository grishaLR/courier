package resolver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

// Zeens records open on zeens.app: a post at its page (a Bluesky like on
// one too, through its subject), an RSVP or comment at its event's page,
// a discussion in Groups. PhotoSky's older records open the same way.
func TestZeensLinks(t *testing.T) {
	const host = "did:plc:host"
	event := "at://" + host + "/app.zeens.event/3ev"
	post := "at://did:plc:me/app.zeens.post/3po"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case strings.HasSuffix(r.URL.Path, "identity.resolveMiniDoc"):
			id := q.Get("identifier")
			handle := map[string]string{host: "host.example", "did:plc:me": "me.example"}[id]
			json.NewEncoder(w).Encode(map[string]string{"did": id, "handle": handle, "pds": "https://" + r.Host + "/pds"})
		case strings.HasSuffix(r.URL.Path, "repo.getRecord"):
			value := map[string]map[string]any{
				"app.zeens.rsvp":         {"status": "going", "subject": map[string]any{"uri": event}},
				"app.zeens.eventComment": {"text": "see you", "event": event},
				"app.bsky.feed.like":     {"subject": map[string]any{"uri": post}},
			}[q.Get("collection")]
			if value == nil {
				w.WriteHeader(404)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"value": value})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	mr := miniredis.RunT(t)
	r := New(redis.NewClient(&redis.Options{Addr: mr.Addr()}), svc.New(svc.Config{HTTP: srv.Client()}))
	r.plcURL = srv.URL + "/plc"
	r.SlingshotURL = srv.URL + "/slingshot"

	ctx := context.Background()
	for uri, want := range map[string]string{
		post:                                     "https://zeens.app/profile/me.example/post/3po",
		"at://did:plc:me/app.photosky.post/3old": "https://zeens.app/profile/me.example/post/3old",
		"at://did:plc:fan/app.bsky.feed.like/3lk":       "https://zeens.app/profile/me.example/post/3po",
		"at://did:plc:fan/app.zeens.rsvp/3rs":           "https://zeens.app/events/host.example/3ev",
		"at://did:plc:fan/app.zeens.eventComment/3c":    "https://zeens.app/events/host.example/3ev",
		"at://did:plc:fan/app.zeens.discussionReply/3d": "https://zeens.app/groups",
		"at://did:plc:me/app.zeens.portfolio/self":      "https://zeens.app/profile/me.example",
	} {
		if got := r.ResolveDeepLink(ctx, uri); got != want {
			t.Errorf("%s: got %s, want %s", uri, got, want)
		}
	}
}
