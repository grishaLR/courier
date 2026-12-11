package bskynotif

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/oauth"
)

// Needs a disposable Redis: REDIS_TEST_ADDR=localhost:6399 go test ./internal/bskynotif
func testGrants(t *testing.T) *Grants {
	addr := os.Getenv("REDIS_TEST_ADDR")
	if addr == "" {
		t.Skip("REDIS_TEST_ADDR not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { rdb.FlushDB(context.Background()); rdb.Close() })
	key := make([]byte, 32)
	rand.Read(key)
	g, err := NewGrants(rdb, base64.StdEncoding.EncodeToString(key))
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// fakeServer is a PDS and authorization server in one.
type fakeServer struct {
	*httptest.Server
	mu            sync.Mutex
	notifications []map[string]any
	accessToken   string // the one the PDS accepts
	refreshToken  string // the one the token endpoint accepts
	refreshes     int
	lists         int // listNotifications calls
	failPages     int // fail this many requests for a later page (with a cursor)
}

func requests(f *fakeServer) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lists
}

func newFakeServer(t *testing.T) *fakeServer {
	f := &fakeServer{accessToken: "a1", refreshToken: "r1"}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/xrpc/app.bsky.notification.listNotifications":
			f.lists++
			if r.Header.Get("atproto-proxy") != appView {
				http.Error(w, "no proxy", 400)
				return
			}
			if r.Header.Get("Authorization") != "DPoP "+f.accessToken {
				w.WriteHeader(401)
				return
			}
			if r.URL.Query().Get("cursor") != "" && f.failPages > 0 {
				f.failPages--
				http.Error(w, "upstream failure", 502)
				return
			}
			// Newest first, paged like Bluesky: the cursor is an offset here.
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			start, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
			if limit <= 0 {
				limit = 50
			}
			end := min(start+limit, len(f.notifications))
			resp := map[string]any{"notifications": f.notifications[min(start, end):end]}
			if end < len(f.notifications) {
				resp["cursor"] = strconv.Itoa(end)
			}
			json.NewEncoder(w).Encode(resp)
		case "/token":
			r.ParseForm()
			if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != f.refreshToken {
				w.WriteHeader(400)
				w.Write([]byte(`{"error":"invalid_grant"}`))
				return
			}
			f.refreshes++
			f.accessToken, f.refreshToken = "a2", "r2"
			json.NewEncoder(w).Encode(map[string]any{"access_token": "a2", "refresh_token": "r2", "sub": "did:plc:me", "expires_in": 600})
		default:
			http.NotFound(w, r)
		}
	}))
	old := oauth.HTTPClient
	oauth.HTTPClient = f.Client()
	t.Cleanup(func() { oauth.HTTPClient = old; f.Close() })
	return f
}

func signIn(t *testing.T, g *Grants, f *fakeServer, scope string, expiresIn int) {
	t.Helper()
	key, _ := oauth.GenerateDPoPKey()
	st := &oauth.OAuthState{
		DID: "did:plc:me", PDS: f.URL, ClientMetaURL: "http://127.0.0.1/client",
		AuthServer: oauth.AuthServerMetadata{Issuer: f.URL, TokenEndpoint: f.URL + "/token"},
		DPoP:       oauth.DPoPKeyToState(key),
	}
	tok := &oauth.TokenResponse{AccessToken: "a1", RefreshToken: "r1", Sub: "did:plc:me", Scope: scope, ExpiresIn: expiresIn}
	if err := g.SaveFromSignIn(context.Background(), st, tok); err != nil {
		t.Fatal(err)
	}
}

func notification(reason, uri string, ago time.Duration, read bool, record map[string]any) map[string]any {
	n := map[string]any{
		"uri": uri, "reason": reason, "isRead": read,
		"author":    map[string]string{"did": "did:plc:them", "handle": "them.test", "displayName": "Them", "avatar": "https://cdn/a.jpg"},
		"indexedAt": time.Now().Add(-ago).UTC().Format(time.RFC3339Nano),
		"record":    record,
	}
	if reason == "like" {
		n["reasonSubject"] = "at://did:plc:me/app.bsky.feed.post/mine"
	}
	return n
}

func collect(g *Grants) (*Fetcher, *[]*Item) {
	var got []*Item
	return NewFetcher(g, func(_ context.Context, it *Item) { got = append(got, it) }), &got
}

const fullScope = "atproto rpc:app.bsky.notification.listNotifications?aud=did:web:api.bsky.app#bsky_appview"

func TestNoGrantWithoutTheScope(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, "atproto", 600)
	if g.Has(context.Background(), "did:plc:me") {
		t.Fatal("a sign-in without the scope must not keep tokens")
	}
}

func TestGrantIsEncrypted(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 600)
	raw := g.rdb.Get(context.Background(), grantKey("did:plc:me")).Val()
	if strings.Contains(raw, "r1") && strings.Contains(raw, "refreshToken") {
		t.Fatal("grant stored in the clear")
	}
}

func TestFetchDeliversNewUnreadNotifications(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 600)
	time.Sleep(5 * time.Millisecond)
	f.notifications = []map[string]any{
		notification("reply", "at://did:plc:them/app.bsky.feed.post/r", 0, false, map[string]any{
			"text": "nice post", "reply": map[string]any{"parent": map[string]string{"uri": "at://did:plc:me/app.bsky.feed.post/mine"}},
		}),
		notification("like", "at://did:plc:them/app.bsky.feed.like/l", 0, false, map[string]any{}),
		notification("like", "at://did:plc:them/app.bsky.feed.like/read", 0, true, map[string]any{}),
		notification("starterpack-joined", "at://did:plc:them/app.bsky.graph.starterpack/s", 0, false, map[string]any{}),
		notification("follow", "at://did:plc:them/app.bsky.graph.follow/old", time.Hour, false, map[string]any{}),
	}
	fe, got := collect(g)
	if err := fe.Fetch(context.Background(), "did:plc:me"); err != nil {
		t.Fatal(err)
	}
	if len(*got) != 2 {
		t.Fatalf("delivered %d, want 2 (reply, like)", len(*got))
	}
	byType := map[classifier.NotificationType]*Item{}
	for _, it := range *got {
		byType[it.Notif.Type] = it
	}
	reply := byType[classifier.Reply]
	if reply == nil || reply.Text != "nice post" || reply.Notif.SubjectURI != "at://did:plc:me/app.bsky.feed.post/mine" || reply.Notif.Collection != "app.bsky.feed.post" {
		t.Errorf("reply = %+v", reply)
	}
	like := byType[classifier.Like]
	if like == nil || like.AuthorName != "Them" || like.AuthorPic == "" || like.Notif.SubjectURI == "" {
		t.Errorf("like = %+v", like)
	}
}

func TestExpiredTokenIsRefreshedOnce(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 1) // expires right away
	fe, _ := collect(g)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ { // concurrent fetches share one refresh
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fe.Fetch(context.Background(), "did:plc:me"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if f.refreshes != 1 {
		t.Fatalf("refreshed %d times, want 1", f.refreshes)
	}
	gr, _ := g.load(context.Background(), "did:plc:me")
	if gr.RefreshToken != "r2" || gr.AccessToken != "a2" {
		t.Fatalf("grant not rotated: %+v", gr)
	}
}

func TestRevokedGrantIsDropped(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 1)
	f.refreshToken = "something else" // revoked server-side
	fe, _ := collect(g)
	if err := fe.Fetch(context.Background(), "did:plc:me"); err != ErrNoGrant {
		t.Fatalf("err = %v, want ErrNoGrant", err)
	}
	if fe.Handles(context.Background(), "did:plc:me") {
		t.Fatal("a dead grant must hand the user back to the firehose path")
	}
}

func TestRevokeDeletesEverything(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 600)
	g.Revoke(context.Background(), "did:plc:me")
	if n := g.rdb.Exists(context.Background(), Keys("did:plc:me")...).Val(); n != 0 {
		t.Fatalf("%d keys left", n)
	}
}

func TestFetchRetriesUntilBlueskyListsTheEvent(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 600)
	debounce, retryDelays = 20*time.Millisecond, []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond}
	defer func() {
		debounce, retryDelays = 1500*time.Millisecond, []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second}
	}()
	time.Sleep(5 * time.Millisecond)

	const like = "at://did:plc:them/app.bsky.feed.like/late"
	delivered := make(chan *Item, 4)
	fe := NewFetcher(g, func(_ context.Context, it *Item) { delivered <- it })
	// Bluesky hasn't indexed the like yet when the first fetch runs.
	fe.Trigger("did:plc:me", like)
	time.Sleep(40 * time.Millisecond)
	f.mu.Lock()
	f.notifications = []map[string]any{notification("like", like, 0, false, map[string]any{})}
	f.mu.Unlock()

	select {
	case it := <-delivered:
		if it.Notif.URI != like {
			t.Fatalf("delivered %s", it.Notif.URI)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the late like was never delivered")
	}
	time.Sleep(200 * time.Millisecond)
	if n := g.rdb.Exists(context.Background(), expectKey("did:plc:me"), retryKey("did:plc:me")).Val(); n != 0 {
		t.Fatal("retry state left behind")
	}
}

func TestSweepFetchesUsersWithAGrantOncePerRound(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 600)
	time.Sleep(5 * time.Millisecond)
	f.notifications = []map[string]any{
		notification("like", "at://did:plc:them/app.bsky.feed.like/l", 0, false, map[string]any{}),
	}
	fe, got := collect(g)
	ctx := context.Background()

	fe.Sweep(ctx, []string{"did:plc:me", "did:plc:nogrant"})
	if len(*got) != 1 {
		t.Fatalf("delivered %d, want 1", len(*got))
	}
	// Same round, any machine: already claimed.
	fe.Sweep(ctx, []string{"did:plc:me"})
	if len(*got) != 1 {
		t.Fatalf("swept twice in one round: delivered %d", len(*got))
	}
}

// A user fetched because of a stream event is left out of the next sweep.
func TestSweepSkipsUsersJustFetched(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 600)
	fe, _ := collect(g)
	ctx := context.Background()
	if err := fe.Fetch(ctx, "did:plc:me"); err != nil {
		t.Fatal(err)
	}
	before := requests(f)
	fe.Sweep(ctx, []string{"did:plc:me"})
	if requests(f) != before {
		t.Fatal("swept a user fetched this round")
	}
}

func TestRevokeTakesTheUserOffTheSweepList(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 600)
	ctx := context.Background()
	if g.rdb.ZScore(ctx, grantsKey, "did:plc:me").Err() != nil {
		t.Fatal("a new grant isn't on the sweep list")
	}
	g.Revoke(ctx, "did:plc:me")
	if g.rdb.ZScore(ctx, grantsKey, "did:plc:me").Err() != redis.Nil {
		t.Fatal("a revoked grant is still on the sweep list")
	}
}

// A grant that ends at refresh leaves the sweep list. One a fetch put
// back (deleted while it ran) is taken off by the next sweep.
func TestDeadGrantLeavesTheSweepList(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 1)
	f.refreshToken = "something else"
	fe, _ := collect(g)
	ctx := context.Background()
	if err := fe.Fetch(ctx, "did:plc:me"); err != ErrNoGrant {
		t.Fatalf("err = %v, want ErrNoGrant", err)
	}
	if g.rdb.ZScore(ctx, grantsKey, "did:plc:me").Err() != redis.Nil {
		t.Fatal("a dead grant is still on the sweep list")
	}
	g.rdb.ZAdd(ctx, grantsKey, redis.Z{Score: 0, Member: "did:plc:me"}) // a fetch in flight put it back
	fe.Sweep(ctx, []string{"did:plc:me"})
	if g.rdb.ZScore(ctx, grantsKey, "did:plc:me").Err() != redis.Nil {
		t.Fatal("the sweep left a dead grant on the list")
	}
}

// A grant saved without the list (an older machine during a deploy) joins
// it at its first fetch.
func TestFetchListsAnUnlistedGrant(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 600)
	fe, _ := collect(g)
	ctx := context.Background()
	g.rdb.ZRem(ctx, grantsKey, "did:plc:me")
	if err := fe.Fetch(ctx, "did:plc:me"); err != nil {
		t.Fatal(err)
	}
	if g.rdb.ZScore(ctx, grantsKey, "did:plc:me").Err() != nil {
		t.Fatal("a fetched grant isn't on the sweep list")
	}
}

// A user on the list who isn't watched (signed out) is taken off.
func TestSweepDropsUnwatchedUsers(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 600)
	fe, _ := collect(g)
	ctx := context.Background()
	fe.Sweep(ctx, []string{"did:plc:someone-else"})
	if g.rdb.ZScore(ctx, grantsKey, "did:plc:me").Err() != redis.Nil {
		t.Fatal("an unwatched user stayed on the sweep list")
	}
}

// Grants saved before the sweep list are listed once, and the mark stops
// later starts from scanning again.
func TestIndexGrantsListsOlderGrants(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 600)
	ctx := context.Background()
	g.rdb.Del(ctx, grantsKey) // as before the list existed
	if err := g.IndexGrants(ctx); err != nil {
		t.Fatal(err)
	}
	if g.rdb.ZScore(ctx, grantsKey, "did:plc:me").Err() != nil {
		t.Fatal("an older grant wasn't listed")
	}
	g.rdb.Del(ctx, grantsKey)
	if err := g.IndexGrants(ctx); err != nil {
		t.Fatal(err)
	}
	if g.rdb.Exists(ctx, grantsKey).Val() != 0 {
		t.Fatal("listed again after the mark was set")
	}
}

// The sweep costs a few commands a round, whatever the number of users:
// only the users due are touched.
func TestSweepSkipsUsersNotDue(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 600)
	fe, _ := collect(g)
	ctx := context.Background()
	fe.markFetched(ctx, "did:plc:me") // fetched just now
	g.rdb.Del(ctx, roundKey)
	before := requests(f)
	fe.Sweep(ctx, []string{"did:plc:me"})
	if requests(f) != before {
		t.Fatal("swept a user who isn't due")
	}
	// Due again once a round has passed.
	g.rdb.ZAdd(ctx, grantsKey, redis.Z{Score: float64(time.Now().Add(-time.Hour).Unix()), Member: "did:plc:me"})
	g.rdb.Del(ctx, roundKey)
	fe.Sweep(ctx, []string{"did:plc:me"})
	if requests(f) == before {
		t.Fatal("a due user wasn't swept")
	}
}

// likes returns n unread likes, newest first, indexed from ago+n seconds
// ago to ago seconds ago.
func likes(prefix string, n int, ago time.Duration) []map[string]any {
	out := make([]map[string]any, n)
	for i := range n {
		out[i] = notification("like", fmt.Sprintf("at://did:plc:them/app.bsky.feed.like/%s%d", prefix, i), ago+time.Duration(i)*time.Second, false, map[string]any{})
	}
	return out
}

// A burst larger than one page between fetches is delivered in full.
func TestFetchPagesBackThroughABurst(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	// Signed in before the burst.
	signIn(t, g, f, fullScope, 600)
	g.rdb.Set(context.Background(), seenKey("did:plc:me"), time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano), 0)
	f.notifications = likes("a", 250, 0)
	fe, got := collect(g)
	if err := fe.Fetch(context.Background(), "did:plc:me"); err != nil {
		t.Fatal(err)
	}
	if len(*got) != 250 {
		t.Fatalf("delivered %d, want all 250", len(*got))
	}
	if n := requests(f); n != 3 {
		t.Fatalf("%d pages, want 3", n)
	}
}

// The next fetch stops where the last one got to, even if older items are
// still unread (a user who never opens Bluesky).
func TestFetchStopsAtTheLastFetch(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 600)
	g.rdb.Set(context.Background(), seenKey("did:plc:me"), time.Now().Add(-20*time.Hour).UTC().Format(time.RFC3339Nano), 0)
	// All unread, 10s apart from 10m back, so the first page ends well
	// past the bookmark less pageOverlap.
	f.notifications = make([]map[string]any, 400)
	for i := range f.notifications {
		f.notifications[i] = notification("like", fmt.Sprintf("at://did:plc:them/app.bsky.feed.like/old%d", i),
			10*time.Minute+time.Duration(i)*10*time.Second, false, map[string]any{})
	}
	fe, got := collect(g)
	ctx := context.Background()
	if err := fe.Fetch(ctx, "did:plc:me"); err != nil {
		t.Fatal(err)
	}
	*got = nil
	before := requests(f)
	f.notifications = append(likes("new", 5, 0), f.notifications...)
	if err := fe.Fetch(ctx, "did:plc:me"); err != nil {
		t.Fatal(err)
	}
	if n := requests(f) - before; n != 1 {
		t.Fatalf("second fetch read %d pages, want 1", n)
	}
	if len(*got) < 5 {
		t.Fatalf("delivered %d, want the 5 new ones", len(*got))
	}
}

// A later page that fails leaves the bookmark where it was, so the next
// fetch pages back over the burst and nothing in it is lost.
func TestFailedPageKeepsTheBookmark(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 600)
	g.rdb.Set(context.Background(), seenKey("did:plc:me"), time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano), 0)
	fe, got := collect(g)
	ctx := context.Background()

	// A first fetch sets the bookmark half an hour back.
	f.notifications = likes("old", 10, 30*time.Minute)
	if err := fe.Fetch(ctx, "did:plc:me"); err != nil {
		t.Fatal(err)
	}

	// A burst of 250 arrives; page 2 fails once.
	f.notifications = append(likes("burst", 250, 0), f.notifications...)
	f.mu.Lock()
	f.failPages = 1
	f.mu.Unlock()
	*got = nil
	if err := fe.Fetch(ctx, "did:plc:me"); err != nil {
		t.Fatal(err)
	}
	if len(*got) != pageLimit {
		t.Fatalf("delivered %d after the failed page, want the first page (%d)", len(*got), pageLimit)
	}
	if err := fe.Fetch(ctx, "did:plc:me"); err != nil {
		t.Fatal(err)
	}

	delivered := map[string]bool{}
	for _, it := range *got {
		delivered[it.Notif.URI] = true
	}
	for i := range 250 {
		if uri := fmt.Sprintf("at://did:plc:them/app.bsky.feed.like/burst%d", i); !delivered[uri] {
			t.Fatalf("%s was never delivered", uri)
		}
	}
}

// A runaway burst is capped at maxPages, newest first.
func TestFetchPagingIsCapped(t *testing.T) {
	g := testGrants(t)
	f := newFakeServer(t)
	signIn(t, g, f, fullScope, 600)
	g.rdb.Set(context.Background(), seenKey("did:plc:me"), time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano), 0)
	f.notifications = likes("a", 800, 0)
	fe, got := collect(g)
	if err := fe.Fetch(context.Background(), "did:plc:me"); err != nil {
		t.Fatal(err)
	}
	if n := requests(f); n != maxPages {
		t.Fatalf("%d pages, want %d", n, maxPages)
	}
	if len(*got) != maxPages*pageLimit {
		t.Fatalf("delivered %d, want %d", len(*got), maxPages*pageLimit)
	}
}

// Sweeps run while no stream is up and once after, never on a healthy day.
func TestSweepsOnlyDuringAndAfterAnOutage(t *testing.T) {
	f := &Fetcher{}
	ctx := context.Background()
	up := true
	covered := func(context.Context) bool { return up }
	down := false
	var got []bool
	for _, u := range []bool{true, true, false, false, true, true, true} {
		up = u
		got = append(got, f.sweepDue(ctx, covered, &down))
	}
	want := []bool{false, false, true, true, true, false, false}
	if !slices.Equal(got, want) {
		t.Fatalf("sweeps %v, want %v", got, want)
	}
	if !f.sweepDue(ctx, nil, &down) {
		t.Fatal("without a way to tell, sweep")
	}
}
