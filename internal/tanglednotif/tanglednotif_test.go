package tanglednotif

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/grishalr/courier-social/internal/bskynotif"
	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/oauth"
)

const me = "did:plc:me"

// fake is the user's PDS (getServiceAuth) and Tangled's service in one.
type fake struct {
	*httptest.Server
	mu    sync.Mutex
	rows  []Row
	auths int
}

func newFake(t *testing.T) *fake {
	f := &fake{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/xrpc/com.atproto.server.getServiceAuth":
			q := r.URL.Query()
			if r.Header.Get("Authorization") != "DPoP a1" || q.Get("aud") != Service || q.Get("lxm") != Method {
				w.WriteHeader(401)
				return
			}
			f.auths++
			json.NewEncoder(w).Encode(map[string]string{"token": "svc"})
		case "/xrpc/" + Method:
			if r.Header.Get("Authorization") != "Bearer svc" {
				w.WriteHeader(401)
				return
			}
			json.NewEncoder(w).Encode(listResponse{Notifications: f.rows})
		default:
			http.NotFound(w, r)
		}
	}))
	old := oauth.HTTPClient
	oauth.HTTPClient = f.Client()
	t.Cleanup(func() { oauth.HTTPClient = old; f.Close() })
	return f
}

func setup(t *testing.T, scope string) (*Fetcher, *fake, *[]*Item) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	key := make([]byte, 32)
	rand.Read(key)
	g, err := bskynotif.NewGrants(rdb, base64.StdEncoding.EncodeToString(key))
	if err != nil {
		t.Fatal(err)
	}
	f := newFake(t)
	dk, _ := oauth.GenerateDPoPKey()
	if err := g.Save(context.Background(), &bskynotif.Grant{
		DID: me, PDS: f.URL, DPoP: oauth.DPoPKeyToState(dk),
		AccessToken: "a1", RefreshToken: "r1", ExpiresAt: time.Now().Add(time.Hour), Scope: scope,
	}); err != nil {
		t.Fatal(err)
	}
	var got []*Item
	fe := NewFetcher(g, rdb, f.Client(), func(_ context.Context, it *Item) { got = append(got, it) })
	fe.endpoint = f.URL
	return fe, f, &got
}

func ago(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339Nano) }

// after is a moment after the first fetch, d into it.
func after(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339Nano) }

// The first fetch only marks where Tangled was first read; after that, new
// unread notifications are delivered once, oldest first, with what they're
// about. Read ones, the user's own, and state changes aren't.
func TestFetchDeliversNewNotifications(t *testing.T) {
	fe, f, got := setup(t, "atproto rpc:app.bsky.notification.listNotifications?aud=x "+Scope)
	ctx := context.Background()
	f.rows = []Row{{Type: "repo_starred", ActorDID: "did:plc:old", URI: "at://did:plc:old/org.tangled.feed.star/1", RepoDID: "did:plc:repo", CreatedAt: ago(time.Hour)}}
	if err := fe.Fetch(ctx, me); err != nil {
		t.Fatal(err)
	}
	if len(*got) != 0 {
		t.Fatalf("first fetch delivered %d (from before it)", len(*got))
	}

	ticket := "at://did:plc:repo/org.tangled.track.ticket/1"
	f.rows = append([]Row{
		{Type: "issue_closed", ActorDID: "did:plc:alt", IssueAt: ticket, CreatedAt: after(5 * time.Second)},
		{Type: "issue_created", ActorDID: "did:plc:alt", IssueAt: ticket, RepoDID: "did:plc:repo", CreatedAt: after(4 * time.Second)},
		{Type: "repo_starred", ActorDID: "did:plc:alt", URI: "at://did:plc:alt/org.tangled.feed.star/2", RepoDID: "did:plc:repo", CreatedAt: after(3 * time.Second)},
		{Type: "followed", ActorDID: "did:plc:read", CreatedAt: after(2 * time.Second), Read: true},
		{Type: "user_mentioned", ActorDID: me, CreatedAt: after(time.Second)},
	}, f.rows...)
	fe.RepoRecord = func(repo string) string {
		if repo == "did:plc:repo" {
			return "at://" + me + "/org.tangled.repo.declaration/courier"
		}
		return ""
	}
	if err := fe.Fetch(ctx, me); err != nil {
		t.Fatal(err)
	}
	if len(*got) != 2 {
		t.Fatalf("delivered %d, want the star and the issue", len(*got))
	}
	star, issue := (*got)[0].Notif, (*got)[1].Notif
	if star.Type != classifier.Star || star.URI != "at://did:plc:alt/org.tangled.feed.star/2" ||
		star.SubjectURI != "at://"+me+"/org.tangled.repo.declaration/courier" || star.Collection != "org.tangled.feed.star" {
		t.Fatalf("star: %+v", star)
	}
	if issue.Type != classifier.Issue || issue.URI != ticket || issue.SubjectURI != ticket ||
		issue.Collection != "org.tangled.track.ticket" || issue.FromDID != "did:plc:alt" || issue.ForDID != me {
		t.Fatalf("issue: %+v", issue)
	}

	// A fetch rereads the last pageOverlap before how far the last one got
	// (Tangled may list slightly out of order; repeats are dropped
	// downstream), but nothing before that.
	*got = nil
	fe.rdb.Set(ctx, upToKey(me), time.Now().Add(10*time.Minute).UTC().Format(time.RFC3339Nano), 0)
	if err := fe.Fetch(ctx, me); err != nil {
		t.Fatal(err)
	}
	if len(*got) != 0 {
		t.Fatalf("delivered %d from before the bookmark", len(*got))
	}
}

// A grant without Tangled's scope (or from before scopes were kept) isn't
// used for Tangled.
func TestFetchNeedsTheScope(t *testing.T) {
	for _, scope := range []string{"", "atproto rpc:app.bsky.notification.listNotifications?aud=x"} {
		fe, f, _ := setup(t, scope)
		if err := fe.Fetch(context.Background(), me); err != ErrNotGranted {
			t.Fatalf("scope %q: %v", scope, err)
		}
		if f.auths != 0 {
			t.Fatalf("scope %q: asked the PDS anyway", scope)
		}
	}
}

func TestGrantAllows(t *testing.T) {
	gr := &bskynotif.Grant{Scope: "atproto " + Scope}
	if !gr.Allows(Method) || gr.Allows("app.bsky.notification.listNotifications") {
		t.Fatal("tangled-only grant")
	}
	old := &bskynotif.Grant{}
	if old.Allows(Method) || !old.Allows("app.bsky.notification.listNotifications") {
		t.Fatal("grant from before scopes were kept")
	}
	if (&bskynotif.Grant{Scope: "rpc:" + Method + "x?aud=*"}).Allows(Method) {
		t.Fatal("another method's scope")
	}
}
