package hydrator

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

type ActorProfile struct {
	DisplayName string `json:"displayName"`
	Avatar      string `json:"avatar"`
	Handle      string `json:"handle"`
}

type Hydrator struct {
	rdb    *redis.Client
	apiURL string
	sc     *svc.Client
	// SlingshotURL is the fallback when Bluesky's API can't be reached:
	// the profile record and handle, read through microcosm's Slingshot.
	// Empty skips it.
	SlingshotURL string
}

// Cache lifetimes: a profile from Slingshot lacks what only Bluesky's API
// knows (a handle it has checked, its CDN avatar), so it's kept briefly and
// replaced by the API's answer once that's back.
const (
	profileTTL         = 4 * time.Hour
	fallbackProfileTTL = 15 * time.Minute
)

func New(rdb *redis.Client, apiURL string, sc *svc.Client) *Hydrator {
	return &Hydrator{rdb: rdb, apiURL: apiURL, sc: sc}
}

func cacheKey(did string) string { return "actor_cache:" + did }

func (h *Hydrator) GetProfile(ctx context.Context, did string) (*ActorProfile, error) {
	// Check cache first
	vals, err := h.rdb.HGetAll(ctx, cacheKey(did)).Result()
	if err == nil && len(vals) > 0 {
		return &ActorProfile{
			DisplayName: vals["displayName"],
			Avatar:      vals["avatar"],
			Handle:      vals["handle"],
		}, nil
	}

	// Bluesky's API first, then Slingshot.
	ttl := profileTTL
	profile, err := h.fetchProfile(ctx, did)
	if err != nil {
		// Only when Bluesky's API couldn't answer. A 4xx is its answer
		// (taken down, deactivated, not found): building a profile from
		// the account's own records would bring back what it hides.
		if !svc.Unreachable(err) {
			return nil, err
		}
		fallback, ferr := h.slingshotProfile(ctx, did)
		if ferr != nil {
			return nil, err
		}
		profile, ttl = fallback, fallbackProfileTTL
	}

	// Cache with its expiry. Written together, and outside the caller's
	// budget: a hash saved without its expiry would never refresh, and a
	// fetch that finished just inside the budget is worth keeping.
	key := cacheKey(did)
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	h.rdb.TxPipelined(wctx, func(p redis.Pipeliner) error {
		p.HSet(wctx, key, map[string]interface{}{
			"displayName": profile.DisplayName,
			"avatar":      profile.Avatar,
			"handle":      profile.Handle,
		})
		p.Expire(wctx, key, ttl)
		return nil
	})

	return profile, nil
}

func (h *Hydrator) fetchProfile(ctx context.Context, did string) (*ActorProfile, error) {
	u := h.apiURL + "/xrpc/app.bsky.actor.getProfile?" + url.Values{"actor": {did}}.Encode()
	var result struct {
		Handle      string `json:"handle"`
		DisplayName string `json:"displayName"`
		Avatar      string `json:"avatar"`
	}
	if err := h.sc.GetJSON(ctx, svc.AppView, u, &result); err != nil {
		return nil, fmt.Errorf("fetch profile: %w", err)
	}
	return &ActorProfile{
		DisplayName: result.DisplayName,
		Avatar:      result.Avatar,
		Handle:      result.Handle,
	}, nil
}

// slingshotProfile builds a profile from the account's own records, read
// through Slingshot: the handle from its identity summary, the name and
// avatar from app.bsky.actor.profile/self. Either half may be missing; it
// fails only when both are.
func (h *Hydrator) slingshotProfile(ctx context.Context, did string) (*ActorProfile, error) {
	if h.SlingshotURL == "" {
		return nil, errors.New("no Slingshot configured")
	}
	base := strings.TrimRight(h.SlingshotURL, "/") + "/xrpc/"
	var (
		wg      sync.WaitGroup
		ident   struct{ DID, Handle string }
		record  struct{ Value profileRecord }
		idErr   error
		profErr error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		idErr = h.sc.GetJSON(ctx, svc.Slingshot, base+"com.bad-example.identity.resolveMiniDoc?"+url.Values{"identifier": {did}}.Encode(), &ident)
	}()
	go func() {
		defer wg.Done()
		profErr = h.sc.GetJSON(ctx, svc.Slingshot, base+"com.atproto.repo.getRecord?"+url.Values{
			"repo": {did}, "collection": {"app.bsky.actor.profile"}, "rkey": {"self"},
		}.Encode(), &record)
	}()
	wg.Wait()

	p := &ActorProfile{}
	if idErr == nil && ident.DID == did && ident.Handle != "handle.invalid" {
		p.Handle = ident.Handle
	}
	if profErr == nil {
		p.DisplayName = record.Value.DisplayName
		if cid := record.Value.Avatar.Ref.Link; cid != "" {
			p.Avatar = "https://cdn.bsky.app/img/avatar/plain/" + url.PathEscape(did) + "/" + url.PathEscape(cid) + "@jpeg"
		}
	}
	if p.Handle == "" && p.DisplayName == "" && p.Avatar == "" {
		return nil, fmt.Errorf("slingshot profile: %v; %v", idErr, profErr)
	}
	return p, nil
}

// profileRecord is the part of app.bsky.actor.profile used here.
type profileRecord struct {
	DisplayName string `json:"displayName"`
	Avatar      struct {
		Ref struct {
			Link string `json:"$link"`
		} `json:"ref"`
	} `json:"avatar"`
}
