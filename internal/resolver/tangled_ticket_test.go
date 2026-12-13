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

// An issue in Tangled's newer model is a ticket in the repo's own DID: it
// opens the repo's issue by number (owner and name from the repo's
// manifest), and previews its title and body, objects holding the text.
// A star opens the repo starred.
func TestTangledTicket(t *testing.T) {
	const repo, owner = "did:plc:repo", "did:plc:owner"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "identity.resolveMiniDoc"):
			id := r.URL.Query().Get("identifier")
			handle := map[string]string{owner: "grishas.space"}[id]
			json.NewEncoder(w).Encode(map[string]string{"did": id, "handle": handle, "pds": "https://" + r.Host + "/pds"})
		case strings.HasSuffix(r.URL.Path, "repo.getRecord") && r.URL.Query().Get("collection") == "org.tangled.feed.star":
			json.NewEncoder(w).Encode(map[string]any{"value": map[string]any{
				"subject": map[string]any{"$type": "org.tangled.feed.star#repo", "identity": repo},
			}})
		case strings.HasSuffix(r.URL.Path, "repo.getRecord") && r.URL.Query().Get("collection") == "org.tangled.repo.manifest":
			json.NewEncoder(w).Encode(map[string]any{"value": map[string]any{
				"declaration": map[string]any{"name": "courier", "owner": owner},
			}})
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
	if got := r.ResolveDeepLink(ctx, "at://"+repo+"/org.tangled.track.ticket/1"); got != "https://tangled.org/grishas.space/courier/issues/1" {
		t.Fatalf("link: %s", got)
	}
	if got := r.ResolveDeepLink(ctx, "at://did:plc:starrer/org.tangled.feed.star/3n4j"); got != "https://tangled.org/grishas.space/courier" {
		t.Fatalf("star link: %s", got)
	}
	ticket := map[string]interface{}{
		"title": map[string]interface{}{"$type": "org.tangled.markup.markdown#inline", "text": "testing courier"},
		"body":  map[string]interface{}{"$type": "org.tangled.markup.markdown", "text": "this is a test"},
	}
	if got := r.TextOf(ctx, "org.tangled.track.ticket", ticket); got != "testing courier — this is a test" {
		t.Fatalf("preview: %q", got)
	}
	comment := map[string]interface{}{"body": map[string]interface{}{"text": "looks good"}}
	if got := r.TextOf(ctx, "org.tangled.feed.comment", comment); got != "looks good" {
		t.Fatalf("comment: %q", got)
	}
}
