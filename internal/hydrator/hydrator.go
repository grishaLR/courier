package hydrator

import (
	"context"
	"fmt"
	"net/url"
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
}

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

	// Fetch from API
	profile, err := h.fetchProfile(ctx, did)
	if err != nil {
		return nil, err
	}

	// Cache with 4hr TTL. Written together, and outside the caller's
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
		p.Expire(wctx, key, 4*time.Hour)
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
