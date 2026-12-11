package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/grishalr/courier-social/internal/resolver"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

// A standard.site subscription names no app; the publication it's to lives
// on one (grisha.pckt.blog), and that's the app it's shown as, from the one
// fetch that also gives the publication's name.
func TestSubscriptionTakesTheAppOfThePublicationsSite(t *testing.T) {
	saved := registry.CatalogAll()
	defer registry.SetCatalog(saved)
	registry.SetCatalog([]registry.CatalogApp{
		{CollectionPrefix: "blog.pckt", AppName: "pckt", AppURL: "https://pckt.blog", FaviconURL: "https://pckt.blog/icon.png"},
	})

	for _, tc := range []struct{ site, app string }{
		{"https://grisha.pckt.blog", "pckt"},
		{"https://grishalr.protoimsg.dev", ""}, // a site no app in the catalog has
	} {
		var fetches atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "getRecord") {
				w.WriteHeader(404)
				return
			}
			fetches.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"value": map[string]any{"name": "grisha", "url": tc.site}})
		}))
		rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
		lr := resolver.New(rdb, svc.New(svc.Config{HTTP: srv.Client()}))
		lr.SlingshotURL = srv.URL

		e := enrichNotification(context.Background(), &classifier.Notification{
			Type: classifier.Subscription, FromDID: "did:plc:them", ForDID: "did:plc:me",
			Collection: "site.standard.graph.subscription",
			URI:        "at://did:plc:them/site.standard.graph.subscription/s1",
			SubjectURI: "at://did:plc:me/site.standard.publication/p1",
		}, nil, nil, lr, nil, nil)
		srv.Close()

		if e.AppName != tc.app || e.SubjectText != "grisha" {
			t.Errorf("%s: app %q, text %q; want app %q, text %q", tc.site, e.AppName, e.SubjectText, tc.app, "grisha")
		}
		if tc.app != "" && e.AppFavicon == "" {
			t.Errorf("%s: no icon", tc.site)
		}
		// The publication is fetched once for both (the deep link may
		// fetch the subscription itself).
		if n := fetches.Load(); n > 2 {
			t.Errorf("%s: %d fetches", tc.site, n)
		}
	}
}
