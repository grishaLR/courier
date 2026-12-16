package registry

import (
	"context"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// OtherAppsPref is the per-app settings key of the switch for apps not in
// the catalog: off, they're quiet unless switched on one by one. Catalog
// apps keep their own switches whatever it says. On when never set.
const OtherAppsPref = "_otherApps"

// maxOtherApps is how many apps outside the catalog are remembered per
// account, the most recent kept.
const maxOtherApps = 50

func otherAppsKey(did string) string { return "other_apps:" + did }

// otherAppsNow is the clock apps are remembered by (tests set it).
var otherAppsNow = time.Now

// OtherApp is an app outside the catalog that has notified someone, named
// by its namespace (com.example for com.example.thing.like).
type OtherApp struct {
	Namespace string `json:"namespace"`
	LastSeen  int64  `json:"lastSeen"`
	Enabled   bool   `json:"enabled"`
}

// Namespace is the part of a collection that names its app: its first two
// segments ("com.example" for "com.example.thing.like"), or "" when it has
// fewer than three.
func Namespace(collection string) string {
	parts := strings.SplitN(collection, ".", 3)
	if len(parts) < 3 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	return parts[0] + "." + parts[1]
}

// NoteOtherApp remembers that an app outside the catalog notified did, so
// the apps can list it with a switch. Catalog apps are left alone. Called
// whether or not the app is switched on: one switched off stays listed.
func (r *Registry) NoteOtherApp(ctx context.Context, did, collection string) {
	if MatchApp(collection, CatalogByCollection()) != nil {
		return
	}
	ns := Namespace(collection)
	if ns == "" {
		return
	}
	key := otherAppsKey(did)
	pipe := r.rdb.Pipeline()
	pipe.ZAdd(ctx, key, redis.Z{Score: float64(otherAppsNow().Unix()), Member: ns})
	pipe.ZRemRangeByRank(ctx, key, 0, -maxOtherApps-1)
	pipe.Expire(ctx, key, userPrefsTTL)
	pipe.Exec(ctx)
}

// OtherApps lists the apps outside the catalog that have notified did,
// newest first, each with whether it's on, and the switch for them all.
func (r *Registry) OtherApps(ctx context.Context, did string) (apps []OtherApp, allOn bool, err error) {
	prefs, err := r.GetAppPreferences(ctx, did)
	if err != nil {
		return nil, false, err
	}
	allOn = true
	if v, ok := prefs[OtherAppsPref]; ok {
		allOn = v
	}
	seen, err := r.rdb.ZRevRangeWithScores(ctx, otherAppsKey(did), 0, -1).Result()
	if err != nil {
		return nil, false, err
	}
	catalog := CatalogByCollection()
	apps = []OtherApp{}
	for _, z := range seen {
		ns, _ := z.Member.(string)
		// A collection of the app's ("com.example.x"), to look it up by.
		probe := ns + ".x"
		// Since added to the catalog: its switch is in the catalog's list.
		if MatchApp(probe, catalog) != nil {
			continue
		}
		apps = append(apps, OtherApp{Namespace: ns, LastSeen: int64(z.Score), Enabled: enabledWith(prefs, probe, catalog)})
	}
	return apps, allOn, nil
}
