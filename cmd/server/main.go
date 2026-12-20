package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/messaging"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/go-chi/httprate"
	"github.com/redis/go-redis/v9"
	"google.golang.org/api/option"

	"github.com/grishalr/courier-social/api/handlers"
	"github.com/grishalr/courier-social/internal/aliases"
	"github.com/grishalr/courier-social/internal/appicons"
	"github.com/grishalr/courier-social/internal/auth"
	"github.com/grishalr/courier-social/internal/blocks"
	"github.com/grishalr/courier-social/internal/bskynotif"
	"github.com/grishalr/courier-social/internal/catchup"
	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/counts"
	"github.com/grishalr/courier-social/internal/detailslink"
	"github.com/grishalr/courier-social/internal/failover"
	"github.com/grishalr/courier-social/internal/hydrator"
	"github.com/grishalr/courier-social/internal/inbound"
	"github.com/grishalr/courier-social/internal/jetstream"
	"github.com/grishalr/courier-social/internal/media"
	"github.com/grishalr/courier-social/internal/moderation"
	"github.com/grishalr/courier-social/internal/netguard"
	"github.com/grishalr/courier-social/internal/oauth"
	"github.com/grishalr/courier-social/internal/push"
	"github.com/grishalr/courier-social/internal/pushbatch"
	"github.com/grishalr/courier-social/internal/pushlimit"
	"github.com/grishalr/courier-social/internal/redisstats"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/grishalr/courier-social/internal/reports"
	"github.com/grishalr/courier-social/internal/resolver"
	"github.com/grishalr/courier-social/internal/spacedust"
	stalesweep "github.com/grishalr/courier-social/internal/stale"
	"github.com/grishalr/courier-social/internal/status"
	"github.com/grishalr/courier-social/internal/subscriptions"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/grishalr/courier-social/internal/tanglednotif"
	"github.com/grishalr/courier-social/internal/threads"
	"github.com/grishalr/courier-social/internal/watchsync"
)

func main() {
	redisURL := env("REDIS_URL", "localhost:6379")
	port := env("PORT", "8080")
	// Comma-separated lists, tried in order; a URL that keeps failing hands
	// over to the next. The Jetstream list runs from Bluesky's instances
	// near Fly's iad region to independent ones run by microcosm.
	// Public Jetstreams, nearest to Fly's iad first, alternating operators
	// so moving to the next one also gets away from an operator's outage.
	// All checked live and replaying from a cursor (Dec 2026); the list of
	// instances and their health is kept at https://pulsar.feeds.blue.
	jetstreamURLs := envList("JETSTREAM_URL",
		"wss://jetstream2.us-east.bsky.network/subscribe",  // Bluesky, Virginia
		"wss://jetstream1.us-east.fire.hose.cam/subscribe", // microcosm, US east
		"wss://nyc.firehose.stream/subscribe",              // firehose.stream, Virginia
		"wss://jetstream1.us-east.bsky.network/subscribe",  // Bluesky, Virginia
		"wss://jetstream.fire.hose.cam/subscribe",          // microcosm, Montreal
		"wss://jet.firehose.stream/subscribe",              // firehose.stream
		"wss://jetstream1.eurosky.network/subscribe",       // Eurosky
		"wss://jetstream.waow.tech/subscribe",              // waow.tech, Germany; keeps an archive
		"wss://jetstream1.us-west.bsky.network/subscribe",  // Bluesky, California
		"wss://sfo.firehose.stream/subscribe",              // firehose.stream, Oregon
		"wss://jetstream2.fr.hose.cam/subscribe",           // microcosm, Germany
		"wss://frankfurt.firehose.stream/subscribe",        // firehose.stream, Frankfurt
		"wss://jetstream2.us-west.bsky.network/subscribe",  // Bluesky, California
		"wss://london.firehose.stream/subscribe",           // firehose.stream, London
		"wss://chennai.firehose.stream/subscribe",          // firehose.stream, Mumbai
	)
	spacedustURLs := envList("SPACEDUST_URL", "wss://spacedust.microcosm.blue/subscribe")
	useSpacedust := env("USE_SPACEDUST", "true") == "true"
	bskyAPIURL := env("BSKY_API_URL", "https://public.api.bsky.app")

	// Redis — supports both redis:// URLs and host:port format
	var rdb *redis.Client
	if strings.HasPrefix(redisURL, "redis://") || strings.HasPrefix(redisURL, "rediss://") {
		opts, err := redis.ParseURL(redisURL)
		if err != nil {
			log.Fatalf("redis: invalid URL: %v", err)
		}
		rdb = redis.NewClient(opts)
	} else {
		rdb = redis.NewClient(&redis.Options{Addr: redisURL})
	}
	// REDIS_COUNT_COMMANDS=1h logs this machine's commands by command and
	// key prefix every hour (any duration), to see what drives the bill.
	if every := env("REDIS_COUNT_COMMANDS", ""); every != "" {
		d, err := time.ParseDuration(every)
		if err != nil || d <= 0 {
			d = time.Hour
		}
		counter := redisstats.New()
		rdb.AddHook(counter)
		go counter.Run(context.Background(), d)
		log.Printf("redis: counting commands, logged every %s", d)
	}
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		log.Fatalf("redis: %v", err)
	}
	log.Println("redis: connected")

	reg := registry.New(rdb)
	threadStore := threads.New(rdb)
	// Signs the link each push carries to its details (see detailsLinkHandler).
	links, err := detailslink.Load(context.Background(), rdb)
	if err != nil {
		log.Fatalf("details links: %v", err)
	}
	// One client for every outside service on the notification path: time
	// limits, a size cap, and a breaker per service so one that's down is
	// skipped instead of slowing every push.
	services := svc.New(svc.Config{})
	// Slingshot (microcosm) caches records and identities: tried before
	// PLC and PDSes, and after Bluesky's API for profiles. "off" skips it.
	slingshotURL := env("SLINGSHOT_URL", "https://slingshot.microcosm.blue")
	if slingshotURL == "off" {
		slingshotURL = ""
	}
	hyd := hydrator.New(rdb, bskyAPIURL, services)
	hyd.SlingshotURL = slingshotURL
	linkResolver := resolver.New(rdb, services)
	// The Bluesky settings: per kind, everyone, people you follow, or no one.
	bsky := &bskyFilter{reg: reg, rdb: rdb, sc: services, appView: strings.TrimRight(bskyAPIURL, "/")}
	// Counts for "Alice and 14 others": "off" turns them off.
	var actionCounts *counts.Counter
	if u := env("CONSTELLATION_URL", "https://constellation.microcosm.blue"); u != "off" {
		actionCounts = counts.New(rdb, services, u)
	}
	linkResolver.SlingshotURL = slingshotURL
	// Fill in notifications stored without some details (a service was
	// down) once it's back.
	go func() {
		d := hydrateDeps{hyd: hyd, lr: linkResolver, reg: reg}
		for range time.Tick(sweepEvery) {
			sweepIncomplete(rdb, d)
		}
	}()

	// Load app catalog from JSON file (fallback to built-in). First: what
	// follows reads it (alias sources, the resolver's app map), and the
	// built-in catalog lacks most of it.
	catalogPath := env("CATALOG_PATH", "web/public/app_catalog.json")
	if apps, err := registry.LoadCatalogFromFile(catalogPath); err == nil {
		registry.SetCatalog(apps)
		log.Printf("loaded %d apps from %s", len(apps), catalogPath)
	} else {
		log.Printf("catalog file not found (%s), using built-in catalog", catalogPath)
	}

	// Accounts each user blocked on Bluesky: their notifications are dropped
	// on every app.
	blockStore := blocks.New(rdb, linkResolver.PDS, netguard.NewClient(15*time.Second))
	// Other DIDs a user owns (Tangled repos have their own): records naming
	// one notify its owner. Which records declare them comes from the
	// catalog's aliasSources.
	aliasStore := aliases.New(rdb, linkResolver.PDS, netguard.NewClient(15*time.Second), registry.AliasSources())
	log.Printf("aliases: declared by %v", aliasStore.Collections())
	// Until a user's list has loaded (their PDS unreachable), Constellation
	// says whether they've blocked an account.
	if u := env("CONSTELLATION_URL", "https://constellation.microcosm.blue"); u != "off" {
		blockStore.UseConstellation(services, u)
	}

	// Load app catalog into resolver for deep link fallback
	catalogMap := registry.CatalogByCollection()
	resolverCatalog := make(map[string]resolver.AppCatalogEntry, len(catalogMap))
	for prefix, app := range catalogMap {
		resolverCatalog[prefix] = resolver.AppCatalogEntry{
			AppURL:           app.AppURL,
			CollectionPrefix: prefix,
		}
	}
	linkResolver.SetCatalog(resolverCatalog)

	// Push dispatcher (optional — works without credentials for dev)
	dispatcher := initPushDispatcher()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Load watched DIDs from Redis
	watchedDIDs, err := reg.GetWatchedDIDs(ctx)
	if err != nil {
		log.Fatalf("failed to load watched DIDs: %v", err)
	}
	log.Printf("loaded %d watched DIDs", len(watchedDIDs))

	// Which fields of other apps' records point at the person they're for.
	classifier.SetSources(registry.NotificationSources())
	classifier.SetKinds(registry.SourceKinds())

	// Seed app registry
	if err := reg.SeedDefaultApps(ctx); err != nil {
		log.Printf("warning: failed to seed app registry: %v", err)
	}

	var didMu sync.RWMutex
	didSet := make(map[string]bool, len(watchedDIDs))
	for _, d := range watchedDIDs {
		didSet[d] = true
	}

	if err := aliasStore.Resync(ctx); err != nil {
		log.Printf("aliases: initial load: %v", err)
	}
	// ownerOf says who a DID a record names is for: a watched user, or the
	// watched owner of an alias, with the record declaring it (the repo).
	ownerOf := func(did string) (owner, subject string, ok bool) {
		didMu.RLock()
		defer didMu.RUnlock()
		if didSet[did] {
			return did, "", true
		}
		if a, found := aliasStore.Owner(did); found && didSet[a.Owner] {
			return a.Owner, a.Record, true
		}
		return "", "", false
	}

	cursor, _ := reg.GetCursor(ctx)

	// Collections for Jetstream fallback (no filter = full firehose)
	_ = []string{} // unused when Spacedust is active

	// Cursor persistence (throttled to every 5s)
	var lastCursorSave time.Time
	onCursor := func(c int64) {
		if time.Since(lastCursorSave) > 5*time.Second {
			reg.SaveCursor(context.Background(), c)
			lastCursorSave = time.Now()
		}
	}

	// Bad token cleanup channel
	badTokens := make(chan string, 100)
	go func() {
		for token := range badTokens {
			if err := reg.RemoveByToken(context.Background(), token); err != nil {
				log.Printf("bad token cleanup error: %v", err)
			} else {
				log.Printf("removed user with bad token %s…", push.TokenPrefix(token))
			}
		}
	}()

	var notifHub *handlers.NotifHub // initialized after oauthSessions

	// Moderation layer — velocity + blocklist checks
	mod := moderation.New(rdb, services)

	// Blog subscription manager
	subMgr := subscriptions.New(rdb)
	subMgr.ResolvePDS = linkResolver.PDS
	if err := subMgr.RebuildFromRedis(ctx, watchedDIDs); err != nil {
		log.Printf("subscriptions: rebuild error: %v", err)
	}

	// markPushed records an accepted push for the sweep, off the delivery
	// path: queued, and at most once an hour per token (the registry
	// keeps the same pace).
	pushedTokens := make(chan string, 256)
	var lastMarked sync.Map // token -> time.Time
	markPushed := func(token string) {
		if t, ok := lastMarked.Load(token); ok && time.Since(t.(time.Time)) < time.Hour {
			return
		}
		lastMarked.Store(token, time.Now())
		select {
		case pushedTokens <- token:
		default: // busy: the next push records it
			lastMarked.Delete(token)
		}
	}
	go func() {
		prune := time.NewTicker(time.Hour)
		defer prune.Stop()
		for {
			select {
			case token, ok := <-pushedTokens:
				if !ok {
					return
				}
				if err := reg.MarkPushed(context.Background(), token); err != nil {
					log.Printf("push: marking %s… pushed: %v", push.TokenPrefix(token), err)
					lastMarked.Delete(token)
				}
			case <-prune.C:
				// Entries past their hour do nothing: drop them.
				lastMarked.Range(func(k, v any) bool {
					if time.Since(v.(time.Time)) >= time.Hour {
						lastMarked.Delete(k)
					}
					return true
				})
			}
		}
	}()

	// sendPush delivers an enriched notification to the user's device, if they
	// have a push target. Shared by the firehose, blog and inbound paths.
	// dispatch sends one push and queues the device token for cleanup if
	// the push service says it's dead.
	dispatch := func(pushNotif *push.Notification) {
		go func(token string) {
			result := dispatcher.Send(pushNotif)
			if result.Err != nil {
				log.Printf("⚠️ push: send failed for %s: %v", push.TokenPrefix(token), result.Err)
			} else {
				log.Printf("✅ push: sent to %s…", push.TokenPrefix(token))
			}
			if result.Success {
				markPushed(token)
			}
			if result.BadToken {
				select {
				case badTokens <- token:
				default:
				}
			}
		}(pushNotif.Token)
	}
	// toDevices sends a push to each of the account's devices that can
	// take one: build makes the push for a device, and the device's
	// address is filled in after. Returns how many were sent.
	toDevices := func(did string, build func(d registry.Device) *push.Notification) int {
		if dispatcher == nil {
			return 0
		}
		devs, err := reg.Devices(context.Background(), did)
		if err != nil {
			log.Printf("⚠️ push: devices of %s: %v", did, err)
			return 0
		}
		sent := 0
		for _, d := range devs {
			if !d.CanPush() {
				continue
			}
			n := build(d)
			n.Token, n.Platform, n.WebPushKeys = d.Token, d.Platform, webPushKeys(d)
			dispatch(n)
			sent++
		}
		return sent
	}
	// several says whether the device has more than one account on it, so
	// a push should say which account it's for.
	several := func(d registry.Device) bool {
		return reg.AccountsOnDevice(context.Background(), d.Token) > 1
	}

	// A burst (a post going viral) gets a few pushes a minute; the rest wait
	// in the inbox, and one quiet push says how many.
	pushLimit := pushlimit.New(rdb, func(did string, held int) {
		user, err := reg.GetUser(context.Background(), did)
		if err != nil {
			return
		}
		log.Printf("📲 push: summary of %d held for %s", held, did)
		toDevices(did, func(d registry.Device) *push.Notification {
			return &push.Notification{
				Title: "Courier", Body: summaryText(held, user.Handle, several(d)),
				Category: string(classifier.Generic),
				Data: map[string]string{
					"type":          string(classifier.Generic),
					"forDid":        did,
					push.DataThread: did + "|summary",
					push.DataQuiet:  "1",
				},
			}
		})
	})

	// buildPush makes the push for one of the account's devices.
	buildPush := func(user *registry.User, enriched *EnrichedNotification, title, body, group string, d registry.Device) *push.Notification {
		pushNotif := &push.Notification{
			Title:    title,
			Body:     body,
			Category: string(enriched.Type),
			Data: map[string]string{
				"type":         string(enriched.Type),
				"uri":          enriched.URI,
				"fromDid":      enriched.FromDID,
				"fromAvatar":   enriched.FromAvatar,
				"appFavicon":   enriched.AppFavicon,
				"appName":      pushAppName(enriched),
				"fromName":     enriched.FromName,
				"fromHandle":   enriched.FromHandle,
				"deepLink":     enriched.DeepLink,
				"subjectText":  enriched.SubjectText,
				push.DataImage: enriched.Image,
				// Per account: one phone can be signed in to several.
				push.DataThread: user.DID + "|" + pushThread(enriched),
				// Which account it's for, so tapping it can switch to that account.
				"forDid": user.DID,
				// What the expanded notification shows, fetched by the
				// phone (see detailsLinkHandler).
				push.DataDetails: links.Sign(user.DID, enriched.URI, d.ID),
			},
		}
		if enriched.ThreadRoot != "" {
			// The thread's summary replaces this push on the phone.
			pushNotif.Data[push.DataGroup] = threadGroup(user.DID, enriched.ThreadRoot)
			pushNotif.Data["threadRoot"] = enriched.ThreadRoot
		}
		// With several accounts on the device, say which one this is for
		// (by handle: not a DID left by an older Android sign-in).
		if user.Handle != "" && !strings.HasPrefix(user.Handle, "did:") && several(d) {
			pushNotif.Data["forHandle"] = user.Handle
		}
		if group != "" && enriched.ThreadRoot == "" {
			// The batch's next update replaces this push on the phone.
			pushNotif.Data[push.DataGroup] = group
		}
		if quietPush(enriched.Type) {
			pushNotif.Data[push.DataQuiet] = "1"
		}
		return pushNotif
	}

	// Likes, reposts and follows batch: the first pushes now, and later
	// ones wait for one update push that replaces it (see pushbatch).
	pushBatch := pushbatch.New(rdb, func(did, key string, b pushbatch.Batch) {
		var enriched EnrichedNotification
		if err := json.Unmarshal(b.Latest, &enriched); err != nil {
			log.Printf("⚠️ push: batch for %s: %v", did, err)
			return
		}
		ctx := context.Background()
		user, err := reg.GetUser(ctx, did)
		if err != nil {
			return
		}
		// Settings may have changed while it waited.
		if !bsky.wants(ctx, user, enriched.Collection, enriched.FromDID, enriched.ViaRepost, enriched.Type) ||
			!reg.IsAppEnabled(ctx, did, enriched.Collection) ||
			blockStore.Blocked(ctx, did, enriched.FromDID) {
			log.Printf("🔍 push: dropping batch update of %s for %s (settings changed)", enriched.Type, did)
			return
		}
		if !pushLimit.Allow(ctx, did) {
			log.Printf("🔍 push: holding batch update for %s (burst)", did)
			return
		}
		enriched.Count = max(enriched.Count, b.Totals[string(enriched.Type)])
		title, body := formatPush(&enriched)
		body = withBatchExtras(body, enriched.Type, b.Totals)
		group := pushbatch.Group(did, key)
		sent := toDevices(did, func(d registry.Device) *push.Notification {
			return buildPush(user, &enriched, title, body, group, d)
		})
		log.Printf("📲 push: batch update of %d for %s (%d device(s))", b.Total(), did, sent)
	})

	sendPush := func(user *registry.User, enriched *EnrichedNotification) {
		if dispatcher == nil {
			log.Printf("⚠️ push: no dispatcher configured")
			return
		}
		group := ""
		if key := batchKey(enriched); key != "" {
			latest, err := json.Marshal(enriched)
			if err == nil {
				if !pushBatch.Offer(context.Background(), user.DID, key, string(enriched.Type), latest) {
					log.Printf("🔍 push: batching %s for %s", enriched.Type, user.DID)
					return
				}
				group = pushbatch.Group(user.DID, key)
			}
		}
		if !pushLimit.Allow(context.Background(), user.DID) {
			log.Printf("🔍 push: holding %s for %s (burst)", enriched.Type, user.DID)
			return
		}
		title, body := formatPush(enriched)
		sent := toDevices(user.DID, func(d registry.Device) *push.Notification {
			return buildPush(user, enriched, title, body, group, d)
		})
		if sent == 0 {
			log.Printf("⚠️ push: no device can take pushes for %s", user.DID)
			return
		}
		log.Printf("📲 push: sending %s to %s (%d device(s))", enriched.Type, user.DID, sent)
	}

	// Bluesky notifications read from Bluesky itself, for users who granted
	// it at sign-in (see internal/bskynotif). Needs GRANT_KEY, which
	// encrypts the stored grants.
	var bskyGrants *bskynotif.Grants
	var bskyFetcher *bskynotif.Fetcher
	if key := os.Getenv("GRANT_KEY"); key != "" {
		g, err := bskynotif.NewGrants(rdb, key)
		if err != nil {
			log.Fatalf("bskynotif: %v", err)
		}
		bskyGrants = g
		bskyFetcher = bskynotif.NewFetcher(g, func(ctx context.Context, it *bskynotif.Item) {
			notif := it.Notif
			did := notif.ForDID
			// Overlapping fetches on two machines can both see an item.
			if !rdb.SetNX(ctx, fmt.Sprintf("bsky_dedup:%s:%s:%s", did, notif.Type, notif.URI), "1", 24*time.Hour).Val() {
				return
			}
			if !mod.Check(ctx, notif.FromDID) {
				return
			}
			user, err := reg.GetUser(ctx, did)
			if err != nil {
				return
			}
			if !bsky.wants(ctx, user, notif.Collection, notif.FromDID, notif.ViaRepost, notif.Type) ||
				!reg.IsAppEnabled(ctx, did, notif.Collection) {
				return
			}
			profile := &hydrator.ActorProfile{DisplayName: it.AuthorName, Handle: it.AuthorAlias, Avatar: it.AuthorPic}
			ectx, cancel := context.WithTimeout(ctx, enrichBudget)
			enriched := enrichNotification(ectx, notif, profile, nil, linkResolver, reg, actionCounts)
			cancel()
			storeNotification(reg, did, enriched)
			log.Printf("📬 bsky %s from %s → %s", notif.Type, notif.FromDID, did)
			notifHub.Broadcast(did, enriched)
			if time.Since(it.IndexedAt) > staleAfter {
				return
			}
			sendPush(user, enriched)
		})
		if d, err := time.ParseDuration(env("BSKY_SWEEP_EVERY", "5m")); err == nil && d > 0 {
			bskyFetcher.SweepEvery = d
		}
		log.Println("bskynotif: reading Bluesky notifications for users who granted it")
	}

	// Shared notification processing — used by both Spacedust and Jetstream
	// wanted runs the checks a notification passes before it's stored:
	// moderation, the user's blocks, their preferences and app settings.
	wanted := func(notif *classifier.Notification) (*registry.User, bool) {
		did := notif.ForDID
		if !mod.Check(context.Background(), notif.FromDID) {
			log.Printf("🔍 mod: blocked %s from %s", notif.Type, notif.FromDID)
			return nil, false
		}
		if blockStore.Blocked(context.Background(), did, notif.FromDID) {
			log.Printf("🔍 block: %s blocked %s", did, notif.FromDID)
			return nil, false
		}
		user, err := reg.GetUser(context.Background(), did)
		if err != nil {
			log.Printf("🔍 no user for %s: %v", did, err)
			return nil, false
		}
		if !bsky.wants(context.Background(), user, notif.Collection, notif.FromDID, notif.ViaRepost, notif.Type) {
			log.Printf("🔍 pref: user %s doesn't want %s", did, notif.Type)
			return nil, false
		}
		// An app outside the catalog is listed for its switch, on or off.
		reg.NoteOtherApp(context.Background(), did, notif.Collection)
		// Check per-app preferences (live streams have their own setting:
		// see liveWatcher)
		if notif.Type != classifier.Live && !reg.IsAppEnabled(context.Background(), did, notif.Collection) {
			log.Printf("🔍 app: user %s has %s disabled", did, notif.Collection)
			return nil, false
		}
		return user, true
	}

	processNotification := func(notif *classifier.Notification) {
		did := notif.ForDID

		// Bluesky events for a user with a grant: ask Bluesky what's new,
		// so their mutes and filters apply.
		if strings.HasPrefix(notif.Collection, "app.bsky.") && bskyFetcher.Handles(context.Background(), did) {
			bskyFetcher.Trigger(did, notif.URI)
			return
		}

		// Dedup — only one machine should process each notification, and a
		// standby replaying an outage mustn't repeat what Spacedust already
		// delivered, so remember for longer than the longest replay.
		dedupKey := fmt.Sprintf("dedup:%s:%s", did, notif.URI)
		if !rdb.SetNX(context.Background(), dedupKey, "1", dedupTTL).Val() {
			log.Printf("🔍 dedup: skipping %s for %s", notif.URI, did)
			return // another machine already processed this
		}
		if archival(notif, time.Now()) {
			log.Printf("🔍 archival: dropping %s from %s", notif.URI, notif.FromDID)
			return
		}

		user, ok := wanted(notif)
		if !ok {
			return
		}

		ectx, cancel := context.WithTimeout(context.Background(), enrichBudget)
		enriched := enrichNotification(ectx, notif, nil, hyd, linkResolver, reg, actionCounts)
		cancel()

		storeNotification(reg, did, enriched)

		log.Printf("📬 %s [%s] from %s → %s", notif.Type, notif.Collection, notif.FromDID, did)

		notifHub.Broadcast(did, enriched)

		if stale(notif, time.Now()) {
			log.Printf("🔍 stale: not pushing %s from %s", notif.URI, notif.FromDID)
			return
		}
		if notif.Type == classifier.Live && !livePushAllowed(context.Background(), rdb, did, notif.FromDID) {
			log.Printf("🔍 live: not pushing %s to %s again so soon", notif.FromDID, did)
			return
		}
		sendPush(user, enriched)
	}

	// A reply in someone's branch of a thread they follow. Not handed to
	// Bluesky's notification list (it has no thread follows); a burst
	// becomes one inbox row and one push, then a quiet summary.
	// The thread stream and its backup, set up with the other streams.
	var threadClient *spacedust.SubjectClient
	var threadFailover *failover.Supervisor
	var sendThreadSummary func(did, root string, window int64)
	deliverThread := func(notif *classifier.Notification, root string) {
		did := notif.ForDID
		ctx := context.Background()
		if !rdb.SetNX(ctx, fmt.Sprintf("dedup:%s:%s", did, notif.URI), "1", dedupTTL).Val() {
			return
		}
		if archival(notif, time.Now()) {
			return
		}
		user, ok := wanted(notif)
		if !ok {
			return
		}
		ectx, cancel := context.WithTimeout(ctx, enrichBudget)
		enriched := enrichNotification(ectx, notif, nil, hyd, linkResolver, reg, actionCounts)
		cancel()
		enriched.ThreadRoot = root
		enriched.Count = 0
		// Stored before it's counted: any row a later reply is told to
		// replace already exists, so a burst never leaves two rows.
		storeNotification(reg, did, enriched)
		burst, err := threadStore.Add(ctx, did, root, enriched.URI)
		if err != nil {
			log.Printf("threads: grouping %s for %s: %v", notif.URI, did, err)
			burst = threads.Burst{N: 1}
		}
		if burst.N > 1 {
			enriched.Count = burst.N
			reg.ReplaceNotification(ctx, did, enriched.URI, enriched)
		}
		if burst.PrevRow != "" {
			reg.DeleteNotification(ctx, did, burst.PrevRow)
		}
		threadStore.Touch(ctx, did, root)
		log.Printf("📬 thread reply %d from %s → %s", burst.N, notif.FromDID, did)
		notifHub.Broadcast(did, enriched)
		if burst.N == 1 && !stale(notif, time.Now()) {
			sendPush(user, enriched)
		}
		if burst.Summarize {
			time.AfterFunc(burst.Wait, func() { sendThreadSummary(did, root, burst.Window) })
		}
	}
	// sendThreadSummary replaces a thread's first push with how many
	// replies its window gathered.
	sendThreadSummary = func(did, root string, window int64) {
		ctx := context.Background()
		n := threadStore.Count(ctx, did, root, window)
		if n < 2 {
			return
		}
		where := "a thread you follow"
		if f, _ := threadStore.Get(ctx, did, root); f != nil && f.Title != "" {
			where = "“" + shorten(f.Title, 60) + "”"
		}
		log.Printf("📲 push: thread summary of %d for %s", n, did)
		toDevices(did, func(registry.Device) *push.Notification {
			return &push.Notification{
				Title: "In a thread you follow", Body: fmt.Sprintf("%d new replies in %s", n, where),
				Category: string(classifier.Thread),
				Data: map[string]string{
					"type":          string(classifier.Thread),
					"forDid":        did,
					"threadRoot":    root,
					push.DataThread: did + "|" + root,
					push.DataGroup:  threadGroup(did, root),
					push.DataQuiet:  "1",
				},
			}
		})
	}
	threadRunner := newThreadRunner(threadStore, rdb, linkResolver.FetchRecordErr,
		func(root string) bool { return threadClient != nil && threadClient.Has(root) }, deliverThread)

	// Process a blog post notification with publication metadata
	processBlogNotification := func(notif *classifier.Notification, pubInfo *subscriptions.PublicationInfo) {
		did := notif.ForDID

		dedupKey := fmt.Sprintf("dedup:%s:%s", did, notif.URI)
		if !rdb.SetNX(context.Background(), dedupKey, "1", 60*time.Second).Val() {
			return
		}
		if archival(notif, time.Now()) {
			return // an imported back catalogue: not news
		}

		if !mod.Check(context.Background(), notif.FromDID) {
			return
		}
		if blockStore.Blocked(context.Background(), did, notif.FromDID) {
			return
		}

		user, err := reg.GetUser(context.Background(), did)
		if err != nil {
			return
		}
		if !wantsNotification(user.Preferences, notif.Type) {
			return
		}

		ectx, cancel := context.WithTimeout(context.Background(), enrichBudget)
		enriched := enrichNotification(ectx, notif, nil, hyd, linkResolver, reg, actionCounts)
		cancel()

		// Override app name/icon with publication info
		if pubInfo != nil {
			if pubInfo.Name != "" {
				enriched.AppName = pubInfo.Name
			}
			if pubInfo.IconURL != "" {
				enriched.AppFavicon = pubInfo.IconURL
			}
		}

		storeNotification(reg, did, enriched)

		log.Printf("📬 %s [%s] from %s → %s", notif.Type, notif.Collection, notif.FromDID, did)

		notifHub.Broadcast(did, enriched)

		if stale(notif, time.Now()) {
			log.Printf("🔍 stale: not pushing %s from %s", notif.URI, notif.FromDID)
			return
		}
		sendPush(user, enriched)
	}

	// Bounded worker pool — event handlers enqueue; workers do the slow Redis/HTTP work.
	// Keeps the Jetstream/Spacedust read goroutines free to drain the TCP buffer.
	type notifJob struct {
		notif   *classifier.Notification
		pubInfo *subscriptions.PublicationInfo // non-nil for blog posts
	}
	const workerCount = 16
	const queueDepth = 512
	notifQueue := make(chan notifJob, queueDepth)
	for i := 0; i < workerCount; i++ {
		go func() {
			for job := range notifQueue {
				if job.pubInfo != nil {
					processBlogNotification(job.notif, job.pubInfo)
				} else {
					processNotification(job.notif)
				}
			}
		}()
	}
	enqueue := func(notif *classifier.Notification, pubInfo *subscriptions.PublicationInfo) {
		select {
		case notifQueue <- notifJob{notif: notif, pubInfo: pubInfo}:
		default:
			log.Printf("⚠️ notif queue full, dropping %s for %s", notif.URI, notif.ForDID)
		}
	}
	// enqueueWait waits for queue space instead of dropping: for a replay,
	// which arrives far faster than live traffic and can't be fetched again.
	enqueueWait := func(ctx context.Context, notif *classifier.Notification) {
		select {
		case notifQueue <- notifJob{notif: notif}:
		case <-ctx.Done():
		}
	}

	// Blog post notification processing — when a subscribed author publishes a new document
	processBlogPost := func(event *jetstream.Event, platform string) {
		if event.Commit == nil || event.Commit.Operation != "create" {
			return
		}

		authorDID := event.Did
		subscribers := subMgr.GetSubscribers(authorDID)
		if len(subscribers) == 0 {
			return
		}

		// Find which publication this document belongs to
		pubURI := subMgr.FindPublicationForDocument(
			context.Background(), authorDID, event.Commit.Collection, event.Commit.Record,
		)

		uri := fmt.Sprintf("at://%s/%s/%s", event.Did, event.Commit.Collection, event.Commit.RKey)

		// Resolve publication info (name + icon) once for all subscribers
		var pubInfo *subscriptions.PublicationInfo
		if pubURI != "" {
			pubInfo = subMgr.ResolvePublicationInfo(context.Background(), pubURI)
		}

		for _, subDID := range subscribers {
			// Check if this subscriber has notifications enabled for this blog
			if pubURI != "" && !subMgr.IsBlogEnabled(context.Background(), subDID, pubURI) {
				continue
			}

			notif := &classifier.Notification{
				Type:       classifier.BlogPost,
				FromDID:    authorDID,
				ForDID:     subDID,
				Collection: event.Commit.Collection,
				URI:        uri,
				Record:     event.Commit.Record,
			}

			// Enqueue for async processing — keeps the event read goroutine free
			enqueue(notif, pubInfo)
		}
	}

	// Handle subscription create/delete events from Jetstream
	processSubscriptionEvent := func(event *jetstream.Event) {
		if event.Commit == nil {
			return
		}
		collection := event.Commit.Collection
		if !subscriptions.IsSubscriptionCollection(collection) {
			return
		}

		didMu.RLock()
		isWatched := didSet[event.Did]
		didMu.RUnlock()
		if !isWatched {
			return
		}

		switch event.Commit.Operation {
		case "create":
			subMgr.HandleNewSubscription(context.Background(), event.Did, collection, event.Commit.Record)
		case "delete":
			subMgr.HandleDeleteSubscription(context.Background(), event.Did, collection, event.Commit.RKey)
		}
	}

	// classifyForWatched queues a notification for every watched user a
	// commit is for. It skips only a user's own writes, as Spacedust does,
	// so one Courier user acting on another's content still notifies them.
	// With wait set (a standby replaying an outage) it waits for queue space
	// instead of dropping, until ctx is done.
	classifyForWatched := func(ctx context.Context, event *jetstream.Event, wait bool) {
		notifs := classifier.ClassifyFor(event, ownerOf)
		for _, notif := range notifs {
			if wait {
				enqueueWait(ctx, notif)
			} else {
				enqueue(notif, nil)
			}
		}
	}

	// Statuses from people Courier users follow, for users who haven't
	// switched statuses off. They arrive only on the undivided Jetstream
	// subscription Spacedust mode makes: in Jetstream-only mode it carries
	// Courier users' own records alone.
	statusW := newStatusWatcher(services, bskyAPIURL, func(ctx context.Context) []string {
		didMu.RLock()
		all := make([]string, 0, len(didSet))
		for did := range didSet {
			all = append(all, did)
		}
		didMu.RUnlock()
		var out []string
		for _, did := range all {
			if reg.IsAppEnabled(ctx, did, resolver.StatusCollection) {
				out = append(out, did)
			}
		}
		return out
	}, func(n *classifier.Notification) { enqueue(n, nil) })
	go statusW.run(ctx)

	// People going live, for users who asked to hear of it. Like statuses,
	// they arrive only in Spacedust mode.
	liveW := newLiveWatcher(services, bskyAPIURL, reg, func() []string {
		didMu.RLock()
		defer didMu.RUnlock()
		all := make([]string, 0, len(didSet))
		for did := range didSet {
			all = append(all, did)
		}
		return all
	}, linkResolver.PDS, func(n *classifier.Notification) { enqueue(n, nil) })
	go liveW.run(ctx)

	// Jetstream event handler (legacy/fallback)
	onJetstreamEvent := func(event *jetstream.Event) {
		// A stream started, or is still going (rewritten every half minute).
		if event.Commit != nil && event.Commit.Collection == resolver.LiveCollection {
			liveW.onEvent(event)
			return
		}
		// A Courier user blocked or unblocked someone.
		if event.Commit != nil && event.Commit.Collection == blocks.Collection {
			didMu.RLock()
			watched := didSet[event.Did]
			didMu.RUnlock()
			if watched {
				switch event.Commit.Operation {
				case "create":
					blockStore.Created(context.Background(), event.Did, event.Commit.RKey, event.Commit.Record)
				case "delete":
					blockStore.Deleted(context.Background(), event.Did, event.Commit.RKey)
				}
			}
			return
		}
		// A Courier user created or deleted a record declaring an alias
		// (a Tangled repo, with its own DID).
		if event.Commit != nil && aliasStore.Declares(event.Commit.Collection) {
			didMu.RLock()
			watched := didSet[event.Did]
			didMu.RUnlock()
			if watched {
				switch event.Commit.Operation {
				case "create", "update": // existing repos get their DID by an update
					aliasStore.WrittenAsync(event.Did, event.Commit.Collection, event.Commit.RKey, event.Commit.Record)
				case "delete":
					aliasStore.Deleted(context.Background(), event.Did, event.Commit.Collection, event.Commit.RKey)
				}
			}
		}
		// In hybrid mode Jetstream only needs to handle non-bsky events.
		// wantedDIDs filters server-side so only events FROM watched users/authors arrive.
		if useSpacedust && event.Commit != nil && strings.HasPrefix(event.Commit.Collection, "app.bsky.") {
			return
		}

		if event.Commit != nil {
			// Blog post from a subscribed author
			if platform, ok := subscriptions.IsDocumentCollection(event.Commit.Collection); ok {
				processBlogPost(event, platform)
			}
			// Subscription creates/deletes from watched users
			processSubscriptionEvent(event)
			statusW.onEvent(event)
		}

		// Scan all watched users to find who this event targets.
		// In hybrid mode this only runs for non-bsky collections (bsky filtered above).
		classifyForWatched(ctx, event, false)
	}

	// Spacedust event handler
	onSpacedustEvent := func(event *spacedust.Event) {
		notif := spacedust.ClassifyLink(event)
		if notif == nil {
			return
		}
		log.Printf("🔍 spacedust event: %s from %s → subject=%s", notif.Collection, notif.FromDID, notif.ForDID)
		// ForDID from Spacedust is the subject (could be AT URI or DID)
		// Extract DID if it's an AT URI
		if strings.HasPrefix(notif.ForDID, "at://") {
			parts := strings.SplitN(strings.TrimPrefix(notif.ForDID, "at://"), "/", 2)
			if len(parts) > 0 {
				notif.ForDID = parts[0]
			}
		}
		routeToOwner(notif, ownerOf)
		// Skip only if the actor is acting on their own content
		if notif.FromDID == notif.ForDID {
			log.Printf("🔍 spacedust: skipping own write from %s", notif.FromDID)
			return
		}
		enqueue(notif, nil)
	}

	// Event source: Spacedust (default) or Jetstream (fallback)
	var sdClient *spacedust.Client
	var jsClient *jetstream.Client
	var sdFailover *failover.Supervisor

	if useSpacedust {
		// Spacedust for all app interactions — sources derived from catalog
		var sdOpts []spacedust.Option
		if os.Getenv("SPACEDUST_INSTANT") == "true" {
			sdOpts = append(sdOpts, spacedust.WithInstant(true))
			log.Println("spacedust: instant mode enabled")
		}
		if catalogSources := registry.SpacedustSources(); len(catalogSources) > 0 {
			srcs := make([]spacedust.Source, len(catalogSources))
			for i, s := range catalogSources {
				srcs[i] = spacedust.Source(s)
			}
			sdOpts = append(sdOpts, spacedust.WithSources(srcs))
			log.Printf("spacedust: %d sources from catalog", len(srcs))
		}
		// Spacedust can't replay, so every reconnect leaves a gap; the
		// failover supervisor replays it from Jetstream. Without a standby
		// (nothing for Jetstream to cover) gaps aren't replayed; the startup
		// log says so.
		sdOpts = append(sdOpts, spacedust.WithOnGap(func(from, to time.Time, requested bool) {
			if sdFailover != nil {
				sdFailover.Gap(from, to, requested)
			}
		}))
		sdClient = spacedust.NewClient(spacedustURLs, append(append([]string{}, watchedDIDs...), aliasStore.All()...), onSpacedustEvent, sdOpts...)
		// Replies in threads people follow, by each thread's first post.
		threadClient = spacedust.NewSubjectClient("spacedust-threads", spacedustURLs, []string{threadSource},
			threadRunner.onLink, func(from, to time.Time, requested bool) {
				threadFailover.Gap(from, to, requested)
			})
		// Its own backup: Jetstream's posts only, matched against the
		// followed threads in memory. It replays the thread stream's gaps
		// and covers its outages without starting the main standby.
		threadFailover = &failover.Supervisor{
			Name:    "spacedust-threads",
			Primary: threadClient.Health,
			Start: func(since time.Time) (func(), func() time.Time) {
				sctx, cancel := context.WithCancel(ctx)
				fb := jetstream.NewClient(jetstreamURLs, nil,
					func(e *jetstream.Event) {
						if c := e.Commit; c != nil && c.Operation == "create" && c.Collection == "app.bsky.feed.post" {
							threadRunner.onPost("at://"+e.Did+"/"+c.Collection+"/"+c.RKey, c.Record)
						}
					},
					jetstream.WithName("jetstream-threads"),
					jetstream.WithCollections([]string{"app.bsky.feed.post"}),
					jetstream.WithCursor(since.UnixMicro()),
					jetstream.WithIdleTimeout(5*time.Minute),
				)
				done := make(chan struct{})
				go func() { fb.Run(sctx); close(done) }()
				return func() { cancel(); <-done }, fb.Position
			},
		}
		log.Println("event source: spacedust (bluesky interactions)")

		// Jetstream handles blog posts and subscription management only.
		// Spacedust is the primary notification source for all app interactions.
		// No wantedDIDs — any author's blog post should arrive, not just Courier users'.
		var jsOpts []jetstream.Option
		jsOpts = append(jsOpts, jetstream.WithOnCursor(onCursor))
		if cursor > 0 {
			jsOpts = append(jsOpts, jetstream.WithCursor(cursor))
		}
		jsCols := append(subscriptions.JetstreamCollections(registry.NonBskyNotificationCollections()), blocks.Collection)
		jsCols = append(jsCols, aliasStore.Collections()...)
		jsCols = append(jsCols, resolver.StatusCollection, resolver.LiveCollection)
		jsOpts = append(jsOpts, jetstream.WithCollections(jsCols))
		// Blocks alone arrive many times a second, so minutes of silence
		// means the stream is stuck even if it still answers pings.
		jsOpts = append(jsOpts, jetstream.WithIdleTimeout(5*time.Minute))
		log.Printf("jetstream: subscribing to %d blog/subscription collections (no DID filter)", len(jsCols))
		jsClient = jetstream.NewClient(jetstreamURLs, nil, onJetstreamEvent, jsOpts...)
		log.Println("event source: jetstream (blog + subscriptions)")

		// While Spacedust is down, a second Jetstream subscription covers the
		// collections only Spacedust was reading, replaying from the moment
		// it dropped so the outage leaves no gap. Events it overlaps with
		// Spacedust on either side are deduplicated downstream.
		standby := standbyCollections(sdClient.Sources(), jsCols)
		if len(standby) == 0 {
			log.Println("failover: no Jetstream standby (every Spacedust collection is already on Jetstream)")
		} else {
			sdFailover = &failover.Supervisor{
				Name:    "spacedust",
				Primary: sdClient.Health,
				Start: func(since time.Time) (func(), func() time.Time) {
					sctx, cancel := context.WithCancel(ctx)
					fb := jetstream.NewClient(jetstreamURLs, nil,
						func(e *jetstream.Event) {
							if e.Commit != nil {
								classifyForWatched(sctx, e, true)
							}
						},
						jetstream.WithName("jetstream-standby"),
						jetstream.WithCollections(standby),
						jetstream.WithCursor(since.UnixMicro()),
						jetstream.WithIdleTimeout(5*time.Minute),
					)
					done := make(chan struct{})
					go func() { fb.Run(sctx); close(done) }()
					// Wait for it to finish, so a quick stop and start
					// never runs two standbys.
					return func() { cancel(); <-done }, fb.Position
				},
			}
			// Covers Spacedust disconnecting, not a Spacedust that stays
			// connected but stops sending: a filtered stream can be quiet
			// for a long time, so silence alone isn't a reliable sign yet.
			log.Printf("failover: Jetstream standby covers %d collections if Spacedust disconnects", len(standby))
		}
	} else {
		var clientOpts []jetstream.Option
		clientOpts = append(clientOpts, jetstream.WithOnCursor(onCursor))
		if cursor > 0 {
			clientOpts = append(clientOpts, jetstream.WithCursor(cursor))
			log.Printf("resuming from cursor %d", cursor)
		}
		// The whole firehose: never quiet for minutes.
		clientOpts = append(clientOpts, jetstream.WithIdleTimeout(5*time.Minute))
		jsClient = jetstream.NewClient(jetstreamURLs, watchedDIDs, onJetstreamEvent, clientOpts...)
		log.Println("event source: jetstream only")
		log.Println("statuses and live streams: off (they come on Spacedust mode's undivided Jetstream subscription)")
	}

	// Spacedust follows alias DIDs (Tangled repos) as it does users, as they
	// appear and go, here or on another machine.
	aliasStore.OnChange = func(added, removed []string) {
		if sdClient == nil {
			return
		}
		for _, d := range added {
			sdClient.AddDID(d)
		}
		for _, d := range removed {
			sdClient.RemoveDID(d)
		}
		sdClient.Reconnect()
	}
	// Hourly (and now), reload the aliases of users not loaded in a day.
	go aliasStore.Run(ctx, func() []string {
		didMu.RLock()
		defer didMu.RUnlock()
		out := make([]string, 0, len(didSet))
		for d := range didSet {
			out = append(out, d)
		}
		return out
	})

	// HTTP API
	// discover finds a user's blog subscriptions in the background.
	discover := func(did string) {
		go func() {
			if err := subMgr.DiscoverAndStore(context.Background(), did); err != nil {
				log.Printf("subscriptions: discovery error for %s: %v", did, err)
				return
			}
			// Pure-Jetstream mode: seed blog author DIDs so their posts arrive.
			if jsClient != nil && !useSpacedust {
				for _, authorDID := range subMgr.GetAuthorDIDs() {
					jsClient.AddDID(authorDID)
				}
				jsClient.Reconnect()
			}
		}()
	}
	// watchLocal starts watching did on this machine only. It returns
	// false if it was already watched, in which case the streams are left
	// alone: a reconnect is only needed for a new DID.
	watchLocal := func(did string) bool {
		didMu.Lock()
		already := didSet[did]
		didSet[did] = true
		didMu.Unlock()
		if already {
			return false
		}
		blockStore.LoadAsync(did)
		aliasStore.LoadAsync(did)
		if sdClient != nil {
			sdClient.AddDID(did)
			sdClient.Reconnect() // Spacedust needs reconnect to update DIDs
		}
		// In hybrid mode Jetstream uses wantedCollections (no DID filter) so no
		// reconnect needed when new users register. Pure-Jetstream mode still needs it.
		if jsClient != nil && !useSpacedust {
			jsClient.AddDID(did)
			jsClient.Reconnect()
		}
		return true
	}
	unwatchLocal := func(did string) {
		didMu.Lock()
		delete(didSet, did)
		didMu.Unlock()
		if sdClient != nil {
			sdClient.RemoveDID(did)
		}
		if jsClient != nil {
			jsClient.RemoveDID(did)
		}
	}
	// addDID runs on the machine that served a registration (Redis already
	// has it) and tells the others. Re-registering (a new device token)
	// refreshes blog subscriptions but doesn't reconnect the streams.
	addDID := func(did string) {
		if watchLocal(did) {
			watchsync.Publish(context.Background(), rdb, "add", did)
		}
		discover(did)
	}
	removeDID := func(did string) {
		unwatchLocal(did)
		watchsync.Publish(context.Background(), rdb, "remove", did)
	}
	// Every machine watches every user: registrations and sign-outs on
	// another machine arrive here, and a comparison with Redis every minute
	// catches anything missed.
	syncer := &watchsync.Syncer{
		RDB: rdb,
		Watching: func(did string) bool {
			didMu.RLock()
			defer didMu.RUnlock()
			return didSet[did]
		},
		Local: func() []string {
			didMu.RLock()
			defer didMu.RUnlock()
			out := make([]string, 0, len(didSet))
			for d := range didSet {
				out = append(out, d)
			}
			return out
		},
		Add: func(did string) {
			if watchLocal(did) {
				// The machine that served the registration may still be
				// discovering; find the subscriptions here too.
				discover(did)
			}
		},
		Remove: unwatchLocal,
	}
	go syncer.Run(ctx)

	// Users who granted Bluesky access are also fetched every few minutes,
	// so they're notified even if every stream is down. Fetches triggered
	// by stream events count, so a busy user isn't fetched twice.
	go bskyFetcher.RunSweeps(ctx, syncer.Local)

	// Batched pushes' updates, from Redis, so a restart doesn't lose one.
	go pushBatch.Run(ctx, 10*time.Second)

	// Tangled's own notifications, for users who granted them at sign-in
	// (internal/tanglednotif): issues opened in their repos, comments,
	// mentions, invites. The streams still deliver stars and follows as
	// they happen; whichever arrives second is dropped by the same dedup.
	if bskyGrants != nil {
		tangledFetcher := tanglednotif.NewFetcher(bskyGrants, rdb, netguard.NewClient(15*time.Second), func(ctx context.Context, it *tanglednotif.Item) {
			notif := it.Notif
			did := notif.ForDID
			if raw, _ := reg.FindNotification(ctx, did, notif.URI); raw != nil {
				return
			}
			if !rdb.SetNX(ctx, fmt.Sprintf("dedup:%s:%s", did, notif.URI), "1", dedupTTL).Val() {
				log.Printf("🔍 dedup: skipping %s for %s (tangled)", notif.URI, did)
				return
			}
			user, ok := wanted(notif)
			if !ok {
				return
			}
			ectx, cancel := context.WithTimeout(ctx, enrichBudget)
			enriched := enrichNotification(ectx, notif, nil, hyd, linkResolver, reg, actionCounts)
			cancel()
			storeNotification(reg, did, enriched)
			log.Printf("📬 tangled %s (%s) %s from %s → %s", notif.Type, it.Kind, notif.URI, notif.FromDID, did)
			notifHub.Broadcast(did, enriched)
			if time.Since(it.CreatedAt) > staleAfter {
				return
			}
			sendPush(user, enriched)
		})
		tangledFetcher.RepoRecord = func(repoDID string) string {
			if a, ok := aliasStore.Owner(repoDID); ok {
				return a.Record
			}
			return ""
		}
		if d, err := time.ParseDuration(env("TANGLED_SWEEP_EVERY", "3m")); err == nil && d > 0 {
			tangledFetcher.SweepEvery = d
		}
		go tangledFetcher.RunSweeps(ctx, syncer.Local)
	}

	// Apps that push to Courier (see internal/inbound). Pushes are relayed
	// through the same preferences, moderation, inbox and device push as
	// firehose notifications.
	inboundStore := inbound.NewStore(rdb)
	deliverInbound := func(ctx context.Context, n *inbound.Notification) {
		did := n.ForDID
		uri := n.App.CollectionPrefix + ":" + n.ID
		// Apps may retry a push; deliver each notification once. If Redis
		// can't answer, deliver anyway: a rare duplicate beats a lost push.
		first, err := rdb.SetNX(ctx, fmt.Sprintf("dedup:%s:%s", did, uri), "1", 10*time.Minute).Result()
		if err != nil {
			log.Printf("inbound: dedup check for %s: %v", did, err)
		} else if !first {
			return
		}
		if n.AuthorDID != "" && !mod.Check(ctx, n.AuthorDID) {
			log.Printf("🔍 mod: blocked inbound %s from %s", n.Kind, n.AuthorDID)
			return
		}
		if n.AuthorDID != "" && blockStore.Blocked(ctx, did, n.AuthorDID) {
			return
		}
		user, err := reg.GetUser(ctx, did)
		if err != nil {
			log.Printf("inbound: load user %s: %v", did, err)
			return
		}
		notifType := classifier.InferType(n.Kind)
		if !wantsNotification(user.Preferences, notifType) ||
			!reg.IsAppEnabled(ctx, did, n.App.CollectionPrefix) {
			return
		}
		enriched := &EnrichedNotification{
			Type:        notifType,
			FromDID:     n.AuthorDID,
			ForDID:      did,
			Collection:  n.App.CollectionPrefix,
			URI:         uri,
			DeepLink:    n.DeepLink,
			FromName:    n.AuthorName,
			FromAvatar:  n.AuthorAvatar,
			AppName:     n.App.AppName,
			AppFavicon:  appIcon(n.App),
			SubjectText: n.Body,
			CreatedAt:   time.Now().UTC().Format(time.RFC3339),
		}
		reg.StoreNotification(ctx, did, enriched)
		log.Printf("📬 inbound %s [%s] → %s", notifType, n.App.CollectionPrefix, did)
		notifHub.Broadcast(did, enriched)
		sendPush(user, enriched)
	}
	inboundH := inbound.NewHandler(inboundStore, env("PUBLIC_API_URL", "https://api.courier.social"), deliverInbound)

	// Signing out also disconnects pushing apps; their next push gets 410 Gone.
	// (Unregister itself deletes the rest of the user's data and session.)
	onUnregister := func(did string) {
		removeDID(did)
		if err := threadStore.Forget(context.Background(), did); err != nil {
			log.Printf("threads: cleanup for %s: %v", did, err)
		}
		if bskyGrants != nil {
			bskyGrants.Revoke(context.Background(), did)
			rdb.Del(context.Background(), tanglednotif.Keys(did)...)
		}
		if err := inboundStore.DeleteAllForUser(context.Background(), did); err != nil {
			log.Printf("inbound: cleanup for %s: %v", did, err)
		}
		if err := subMgr.Forget(context.Background(), did); err != nil {
			log.Printf("blog subscriptions: cleanup for %s: %v", did, err)
		}
	}

	// Every machine shares its view of the streams through Redis: any of
	// them can deliver (dedup), so a stream that's down on one machine but
	// up on another delays nothing.
	machineID := env("FLY_MACHINE_ID", "")
	if machineID == "" {
		machineID, _ = os.Hostname()
	}
	board := status.NewBoard(rdb)
	localHealth := func() status.MachineHealth {
		m := status.MachineHealth{Machine: machineID, At: time.Now().UTC()}
		if sdClient != nil {
			h := sdClient.Health()
			m.Spacedust = &h
			m.Covering = sdFailover.Covering()
		}
		if jsClient != nil {
			h := jsClient.Health()
			m.Jetstream = &h
		}
		if threadClient != nil {
			h := threadClient.Health()
			m.Threads = &h
			m.ThreadsCovering = threadFailover.Covering()
		}
		return m
	}
	go func() {
		for {
			pctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := board.Publish(pctx, localHealth()); err != nil {
				log.Printf("⚠️ status: publishing health: %v", err)
			}
			cancel()
			time.Sleep(30 * time.Second)
		}
	}()

	// Missed-activity catch-up: machines with a working stream move the
	// shared clock; a stretch nobody covered becomes a window, filled into
	// inboxes from Constellation, never pushed.
	var catchups *catchupRunner
	if u := env("CONSTELLATION_URL", "https://constellation.microcosm.blue"); u != "off" {
		// Its own client: catch-up runs in the background and can wait
		// longer for Constellation (a busy account's links take seconds)
		// than the block check before a push, and its failures shouldn't
		// open the breaker that check uses.
		catchupSvc := svc.New(svc.Config{Timeouts: map[string]time.Duration{svc.Constellation: 10 * time.Second}})
		bf := catchup.NewBackfiller(rdb, catchupSvc, u)
		bf.Sources = map[string]bool{}
		for _, s := range registry.SpacedustSources() {
			bf.Sources[s] = true
		}
		var prefixes []string
		for _, app := range registry.CatalogAll() {
			prefixes = append(prefixes, app.Prefixes()...)
		}
		repoTargets := catchup.RepoTargets(catchupSvc, linkResolver.PDS, prefixes)
		bf.Targets = func(ctx context.Context, did string, w catchup.Window) []string {
			return append(repoTargets(ctx, did, w), aliasStore.Of(did)...)
		}
		bf.Deliver = func(ctx context.Context, did string, l catchup.Link) bool {
			notif := spacedust.ClassifyLink(&spacedust.Event{Kind: "link", Link: spacedust.Link{
				Operation: "create", Source: l.Source, SourceRecord: l.Record, Subject: l.Target,
			}})
			if notif == nil || notif.FromDID == did {
				return false
			}
			notif.ForDID = did
			if a, ok := aliasStore.Owner(notif.SubjectURI); ok && a.Owner == did {
				notif.SubjectURI = a.Record
			}
			// Bluesky for a user with a grant: the Bluesky fetch pages
			// back to its last fetch, with their mutes and filters.
			if strings.HasPrefix(notif.Collection, "app.bsky.") && bskyFetcher.Handles(ctx, did) {
				return false
			}
			if raw, _ := reg.FindNotification(ctx, did, notif.URI); raw != nil {
				return false
			}
			// Claim it, so a replay arriving later doesn't push it.
			if !rdb.SetNX(ctx, fmt.Sprintf("dedup:%s:%s", did, notif.URI), "1", dedupTTL).Val() {
				return false
			}
			if archival(notif, time.Now()) {
				return false
			}
			if _, ok := wanted(notif); !ok {
				return false
			}
			ectx, cancel := context.WithTimeout(ctx, hydrateBudget)
			e := enrichNotification(ectx, notif, nil, hyd, linkResolver, reg, nil)
			cancel()
			e.CreatedAt = l.Made.UTC().Format(time.RFC3339)
			e.Missed = true
			// In time order, not on top: apps that show the list as
			// sent (Android) would put last week's likes above today's.
			sctx, scancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer scancel()
			if err := reg.InsertNotificationByTime(sctx, did, e.CreatedAt, e); err != nil {
				log.Printf("catchup: store for %s: %v", did, err)
				return false
			}
			if len(e.Incomplete) > 0 {
				reg.MarkIncomplete(sctx, did)
			}
			return true
		}
		catchups = &catchupRunner{rdb: rdb, reg: reg, bf: bf, now: time.Now}
		clock := catchup.NewClock(rdb)
		go func() {
			lastRun := time.Now()
			for range time.Tick(30 * time.Second) {
				m := localHealth()
				covered := m.Covering ||
					(m.Spacedust != nil && m.Spacedust.Connected) ||
					(m.Spacedust == nil && m.Jetstream != nil && m.Jetstream.Connected)
				ran := false
				if covered {
					if _, ok := clock.Covered(context.Background()); ok {
						// In the background: a long run mustn't stop this
						// machine moving the clock (all() locks itself).
						go catchups.all()
						ran = true
					}
				}
				// Retry what failed (Constellation down too) now and then.
				if !ran && time.Since(lastRun) > 10*time.Minute {
					go catchups.all()
					ran = true
				}
				if ran {
					lastRun = time.Now()
				}
			}
		}()
	}

	// What /status reports, cached briefly: apps poll it to show an
	// outage banner.
	var statusMu sync.Mutex
	var statusCached status.Report
	statusReport := func() status.Report {
		statusMu.Lock()
		defer statusMu.Unlock()
		if time.Since(statusCached.CheckedAt) < 5*time.Second {
			return statusCached
		}
		// Not the request's context: a client hanging up mustn't read as
		// Redis being down, cached for everyone.
		pctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		in := status.Inputs{Now: time.Now().UTC(), RedisErr: rdb.Ping(pctx).Err(), Services: services.Health()}
		// This machine's live view, plus the others' from Redis.
		machines := []status.MachineHealth{localHealth()}
		if others, err := board.All(pctx); err == nil {
			for _, m := range others {
				if m.Machine != machineID {
					machines = append(machines, m)
				}
			}
		}
		in.Spacedust, in.Jetstream, in.StandbyCovering = status.Merge(machines)
		in.Threads, in.ThreadsCovering = status.MergeThreads(machines)
		statusCached = status.Build(in)
		return statusCached
	}

	// A test push to the caller's own device, with the current status, so
	// the app can say why it might not arrive.
	// currentDevice finds the device making a request; set once the
	// handlers exist.
	var currentDevice func(r *http.Request) *registry.Device
	// testPush sends a test to the device asking, or with an {id} in the
	// path, to another of the account's devices.
	testPush := func(w http.ResponseWriter, r *http.Request) {
		did := handlers.AuthedDID(r)
		w.Header().Set("Content-Type", "application/json")
		resp := struct {
			Sent   bool          `json:"sent"`
			Error  string        `json:"error,omitempty"`
			Status status.Report `json:"status"`
		}{Status: statusReport()}
		reply := func(code int) {
			w.WriteHeader(code)
			json.NewEncoder(w).Encode(resp)
		}
		var target *registry.Device
		if id := chi.URLParam(r, "id"); id != "" {
			target, _ = reg.Device(r.Context(), did, id)
			if target == nil {
				resp.Error = "That device isn't signed in anymore."
				reply(http.StatusNotFound)
				return
			}
		} else if currentDevice != nil {
			target = currentDevice(r)
		}
		switch {
		case target == nil || !target.CanPush():
			resp.Error = "This device hasn't registered for notifications. Check that notifications are allowed for Courier in Settings."
			if target != nil && chi.URLParam(r, "id") != "" {
				resp.Error = "That device hasn't registered for notifications. Check that notifications are allowed for Courier on it."
			}
			reply(http.StatusConflict)
			return
		case dispatcher == nil:
			resp.Error = "Courier can't send notifications right now."
			reply(http.StatusServiceUnavailable)
			return
		}
		n := &push.Notification{
			Title:    "Courier test",
			Body:     "Notifications are working.",
			Token:    target.Token,
			Platform: target.Platform,
			// The app treats an unknown type as a plain alert.
			Category:    "test",
			WebPushKeys: webPushKeys(*target),
			Data: map[string]string{
				"type":          "test",
				"forDid":        did,
				push.DataThread: did + "|test",
			},
		}
		// The limit covers queueing too: SendAsync blocks while the push
		// queue is full, which is when someone is most likely testing.
		timeout := time.NewTimer(10 * time.Second)
		defer timeout.Stop()
		results := make(chan *push.Result, 1)
		go dispatcher.SendAsync(n, results)
		select {
		case res := <-results:
			if res.Err != nil {
				resp.Error = "The push service didn't accept it: " + res.Err.Error()
				if res.BadToken {
					resp.Error = "This device's push token has expired. Reopen Courier to refresh it, then try again."
					select {
					case badTokens <- target.Token:
					default:
					}
				}
				reply(http.StatusBadGateway)
				return
			}
			resp.Sent = true
			log.Printf("📲 push: test sent to %s", did)
			reply(http.StatusOK)
		case <-timeout.C:
			resp.Error = "The push service didn't answer in time."
			reply(http.StatusGatewayTimeout)
		}
	}

	oauthSessions := oauth.NewSessionStore(rdb)
	h := handlers.New(reg, handlers.ResolveDID(bskyAPIURL), addDID, onUnregister).
		WithBlueskyConnected(bskyFetcher.Handles).
		WithHandleLookup(func(ctx context.Context, did string) string {
			if p, err := hyd.GetProfile(ctx, did); err == nil {
				return p.Handle
			}
			return ""
		}).
		WithUnifiedPush(dispatcher.VAPIDPublicKey()).
		WithSessionEnd(oauthSessions.DeleteSession).
		WithSessionList(oauthSessions.Live, oauthSessions.EndSessionHash)
	currentDevice = h.CurrentDevice
	// Sessions from before the per-account lists: list them once, before
	// serving, so signing out knows whether another device is still
	// signed in. (Quick: one SCAN over the session keys.)
	if err := oauthSessions.IndexExisting(ctx); err != nil {
		log.Printf("sessions: listing existing: %v", err)
	}
	// When devices went live: only sessions from before may claim an
	// account's device from before.
	if since, err := reg.DevicesSince(ctx); err != nil {
		log.Printf("devices: start time: %v", err)
	} else {
		h.WithDevicesSince(since)
	}

	// The stale-account sweep: daily; reports only until SWEEP_ENABLED.
	// ADMIN_DIDS (comma-separated) get a push when its list changes.
	sweepMode := env("SWEEP_ENABLED", "")
	adminDIDs := strings.FieldsFunc(env("ADMIN_DIDS", ""), func(r rune) bool { return r == ',' || r == ' ' })
	sweeper := &stalesweep.Sweeper{
		Reg:        reg,
		RDB:        rdb,
		DIDs:       reg.GetWatchedDIDs,
		Live:       oauthSessions.Live,
		EndSession: oauthSessions.EndSessionHash,
		OnDelete:   onUnregister,
		Check: func(ctx context.Context, did string, d registry.Device) stalesweep.CheckResult {
			if dispatcher == nil {
				return stalesweep.CheckNotSent
			}
			res := dispatcher.Send(&push.Notification{
				Token: d.Token, Platform: d.Platform, WebPushKeys: webPushKeys(d),
				Check: true, CheckDelivers: d.Checks,
			})
			switch {
			case res.BadToken:
				return stalesweep.CheckDead
			case res.Success:
				return stalesweep.CheckAccepted
			case res.ValidatedOnly:
				return stalesweep.CheckUnknown
			default:
				log.Printf("sweep: check of %s's %s: %v", did, d.ID, res.Err)
				return stalesweep.CheckFailed
			}
		},
		Notify: func(n stalesweep.Notice) {
			body := sweepPushBody(n)
			for _, admin := range adminDIDs {
				toDevices(admin, func(registry.Device) *push.Notification {
					data := map[string]string{
						"type": "sweep", "forDid": admin,
						// One report push on the phone: the next replaces it.
						push.DataGroup: "sweep",
					}
					category := "sweep"
					if n.Pending > 0 {
						// Long-press, Remove: POST /admin/sweep/apply with it.
						category = "sweepApprove"
						data["sweepSig"] = n.Sig
					} else {
						data[push.DataQuiet] = "1"
					}
					return &push.Notification{Title: "Courier sweep", Body: body, Category: category, Data: data}
				})
			}
		},
		// "1": act; "approve": act on what an admin approves from the push.
		Enabled: sweepMode == "1" || sweepMode == "approve",
		Approve: sweepMode == "approve",
	}
	go sweeper.RunDaily(ctx)
	// "Report a concern" in the apps: kept 90 days, and the admins get a push
	// with it at once (child safety reports must reach a person quickly).
	reportH := handlers.NewReportHandlers(reports.New(rdb), func(rep reports.Report) {
		if len(adminDIDs) == 0 {
			log.Printf("⚠️ report %s: no ADMIN_DIDS to tell", rep.ID)
			return
		}
		body := reportPushBody(rep, func(did string) string {
			if u, err := reg.GetUser(context.Background(), did); err == nil && u.Handle != "" {
				return "@" + u.Handle
			}
			return did
		})
		for _, admin := range adminDIDs {
			toDevices(admin, func(registry.Device) *push.Notification {
				return &push.Notification{
					Title: "Courier report: " + reports.Categories[rep.Category], Body: body, Category: "report",
					Data: map[string]string{"type": "report", "forDid": admin, "reportId": rep.ID},
				}
			})
		}
	})
	blogH := handlers.NewBlogHandlers(subMgr)
	notifHub = handlers.NewNotifHub(oauthSessions)
	authService := auth.NewService(rdb)
	ah := handlers.NewAuthHandlers(authService, oauthSessions)
	oauthBaseURL := env("BASE_URL", "https://courier.social")
	// The client key makes Courier a confidential OAuth client (see
	// internal/oauth/client_auth.go). Production needs it: the published
	// client metadata says private_key_jwt.
	if key := os.Getenv("OAUTH_CLIENT_KEY"); key != "" {
		if err := oauth.SetClientKey(key, os.Getenv("OAUTH_CLIENT_KEY_ID")); err != nil {
			log.Fatalf("oauth: %v", err)
		}
		log.Println("oauth: confidential client")
	} else if !strings.HasPrefix(oauthBaseURL, "http://localhost") {
		log.Println("⚠️ oauth: OAUTH_CLIENT_KEY not set; sign-in will fail against the published client metadata")
	}
	iconH := handlers.NewIconHandler(appicons.New(rdb, netguard.NewClient(10*time.Second)))
	oh := handlers.NewOAuthHandlers(oauthSessions, oauthBaseURL)
	if bskyGrants != nil && oauth.Confidential() {
		oh.WithSignInGrant(bskynotif.Scope+" "+tanglednotif.Scope, bskyGrants.SaveFromSignIn)
	}
	connectH := handlers.NewConnectHandlers(oh, inboundStore, inboundH).
		WithAppEnabler(func(ctx context.Context, did, app string) error {
			return reg.SetAppPreferences(ctx, did, map[string]bool{app: true})
		})

	r := chi.NewRouter()
	r.Use(middleware.RequestLogger(redactingLogFormatter{&middleware.DefaultLogFormatter{Logger: log.New(os.Stdout, "", log.LstdFlags)}}))
	r.Use(middleware.Recoverer)
	// CORS before the rate limit, so even a rate-limited answer (429)
	// carries its headers: the status page must be able to tell "slow down"
	// from "not answering".
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   []string{"https://courier.social", "https://www.courier.social", "http://localhost:*"},
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Content-Type", "X-DID", "Authorization"},
		AllowCredentials: true,
	}))
	r.Use(publicStatusCORS)
	// Apps push every user's notifications from their own servers, so a
	// per-IP limit would cap all relayed pushes together. Inbound pushes are
	// limited per subscription instead (see the route below).
	ipLimit := httprate.Limit(60, time.Minute, httprate.WithKeyFuncs(clientIPKey))
	r.Use(func(next http.Handler) http.Handler {
		limited := ipLimit(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Limited by their own key: inbound pushes per subscription,
			// details links per device (phones share IPs behind carrier NAT).
			if strings.HasPrefix(r.URL.Path, "/inbound/webpush/") || r.URL.Path == "/notifications/details/link" {
				next.ServeHTTP(w, r)
				return
			}
			limited.ServeHTTP(w, r)
		})
	})

	// "See more": a notification's full text and media, fetched on tap (in
	// the app) or when it's expanded (by the phone, with the push's link).
	var backlinks media.Backlinks
	if u := env("CONSTELLATION_URL", "https://constellation.microcosm.blue"); u != "off" {
		backlinks = constellationBacklinks(services, u)
	}
	detailsD := detailsDeps{
		reg: reg, rdb: rdb, details: newDetails(linkResolver.FetchRecordErr, backlinks,
			withStreamLabels(appViewLabels(services, bskyAPIURL), appViewProfile(services, bskyAPIURL), linkResolver.FetchRecordErr)),
		profile: appViewProfile(services, bskyAPIURL), links: links,
	}

	// ── Public API (no auth required) ──────────────────────
	r.Group(func(r chi.Router) {
		// A notification's details for the phone's notification
		// extensions, by the signed link its push carried.
		// One per long-press (iOS) or arriving push (Android). Each device
		// is limited after its link checks out (detailsLinkHandler); this
		// only bounds an IP's tries, forged ones included, loosely enough
		// for many phones behind one carrier NAT.
		r.With(httprate.Limit(600, time.Minute, httprate.WithKeyFuncs(clientIPKey))).
			Post("/notifications/details/link", detailsLinkHandler(detailsD))

		// Auth flow
		r.Post("/auth/challenge", ah.RequestChallenge)
		r.Post("/auth/verify", ah.VerifyChallenge)

		// OAuth flow
		r.Get("/oauth-client-metadata.json", oh.ClientMetadata)
		r.Get("/oauth/jwks.json", oh.JWKS)
		r.Get("/icons/{file}", iconH.Serve)
		r.Post("/auth/oauth/start", oh.Start)
		r.Post("/auth/oauth/exchange", oh.Exchange)
		r.Get("/auth/callback", oh.Callback)
		r.Get("/auth/session", oh.GetSession)
		r.Post("/auth/logout", oh.Logout)

		// Sign-out fallback when the session has expired (see ReleaseDeviceToken)
		r.Post("/device-token/release", h.ReleaseDeviceToken)

		// App catalog (read-only)
		catalogH := handlers.NewCatalogHandlers(reg)
		r.Get("/catalog", catalogH.GetCatalog)
		r.Get("/catalog/user", catalogH.GetUserApps)
		r.Get("/catalog/alternatives", catalogH.GetAlternatives)

		// App registry (read-only)
		appH := handlers.NewAppHandlers(reg)
		r.Get("/apps", appH.ListApps)
		r.Get("/apps/lookup", appH.LookupApp)

		// Push transports the server supports (UnifiedPush VAPID key)
		r.Get("/push/config", h.PushConfig)

		// Service health, for the app's outage banner and the status page.
		// Under the global per-IP limit only: the 5s cache handles load.
		r.Get("/status", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "public, max-age=5")
			json.NewEncoder(w).Encode(statusReport())
		})

		// Web Push from apps that push to Courier; authenticated by the
		// unguessable subscription id and the app's pinned VAPID key.
		r.With(httprate.Limit(120, time.Minute, httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
			return r.URL.Path, nil
		}))).Post("/inbound/webpush/{id}", inboundH.ServeHTTP)
	})

	// ── Protected API (requires authenticated session) ───
	r.Group(func(r chi.Router) {
		r.Use(handlers.RequireAuth(oauthSessions))
		r.Post("/register", h.Register)
		r.Get("/preferences", h.GetPreferences)
		r.Put("/preferences", h.UpdatePreferences)
		r.Get("/preferences/bluesky", h.GetBlueskyPreferences)
		r.Put("/preferences/bluesky", h.UpdateBlueskyPreferences)
		r.Get("/preferences/live", liveW.getSettings)
		r.Put("/preferences/live", liveW.putLevel)
		r.Post("/preferences/live/people", liveW.addPerson(handlers.ResolveDID(bskyAPIURL)))
		r.Delete("/preferences/live/people", liveW.removePerson)
		r.Put("/device-token", h.UpdateDeviceToken)
		r.Delete("/unregister", h.Unregister)
		r.Delete("/account", h.DeleteAccount)
		r.Post("/report", reportH.Submit)
		// Where the account's pushes go: list, remove, test one.
		r.Get("/devices", h.ListDevices)
		r.Put("/devices/current", h.SetCurrentNotifications)
		r.Post("/devices/current/active", h.MarkCurrentActive)
		// The stale sweep's report, approved from its push (admins only).
		r.Post("/admin/sweep/apply", sweepApplyHandler(sweeper, adminDIDs))
		r.Delete("/devices/{id}", h.RemoveDevice)
		r.Get("/notifications/{did}", h.GetNotifications)
		r.Delete("/notifications", h.ClearNotifications)
		r.Post("/notifications/delete", h.DeleteNotification)
		r.With(httprate.Limit(30, time.Minute, httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
			return handlers.AuthedDID(r), nil
		}))).Post("/notifications/hydrate", hydrateHandler(hydrateDeps{hyd: hyd, lr: linkResolver, reg: reg}))
		// Following threads.
		follow, silence, listThreads, getThreadSettings, putThreadSettings :=
			threadDeps{store: threadStore, fetch: linkResolver.FetchRecordErr}.routes()
		r.With(httprate.Limit(30, time.Minute, httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
			return handlers.AuthedDID(r), nil
		}))).Group(func(r chi.Router) {
			r.Post("/threads/follow", follow)
			r.Post("/threads/silence", silence)
		})
		r.Get("/threads", listThreads)
		r.Get("/threads/settings", getThreadSettings)
		r.Put("/threads/settings", putThreadSettings)
		r.With(httprate.Limit(60, time.Minute, httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
			return handlers.AuthedDID(r), nil
		}))).Post("/notifications/details", detailsHandler(detailsD))
		if catchups != nil {
			r.Get("/catchup", catchups.handler)
			r.With(httprate.Limit(3, time.Minute, httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
				return handlers.AuthedDID(r), nil
			}))).Post("/catchup", catchups.handler)
		}
		r.With(httprate.Limit(5, time.Minute, httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
			return handlers.AuthedDID(r), nil
		}))).Post("/notifications/test", testPush)
		r.With(httprate.Limit(5, time.Minute, httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
			return handlers.AuthedDID(r), nil
		}))).Post("/devices/{id}/test", testPush)

		// User catalog preferences (write)
		catalogH := handlers.NewCatalogHandlers(reg)
		r.Get("/catalog/user/prefs", catalogH.GetAppPrefs)
		r.Get("/catalog/user/other-apps", catalogH.GetOtherApps)
		r.Put("/catalog/user/prefs", catalogH.SetAppPrefs)
		r.Get("/catalog/user/preferred", catalogH.GetPreferredApps)
		r.Put("/catalog/user/preferred", catalogH.SetPreferredApps)
		r.Post("/catalog/user/pin", catalogH.PinApp)
		r.Delete("/catalog/user/pin", catalogH.UnpinApp)

		// App suggestions
		appH := handlers.NewAppHandlers(reg)
		r.Post("/apps/suggest", appH.SuggestApp)

		// Apps that push to Courier
		r.Get("/connect", connectH.List)
		r.Post("/connect/{app}/start", connectH.Start)
		r.Delete("/connect/{app}", connectH.Disconnect)

		// Blog subscriptions
		r.Get("/subscriptions/blogs", blogH.GetBlogSubs)
		r.Put("/subscriptions/blogs", blogH.SetBlogPref)
		r.Post("/subscriptions/blogs/refresh", blogH.RefreshBlogSubs)
	})

	// WebSocket (handles its own first-message auth)
	r.Get("/ws/notifications/{did}", notifHub.Subscribe)

	// Start event source
	if sdClient != nil {
		go func() {
			if err := sdClient.Run(ctx); err != nil && err != context.Canceled {
				log.Printf("spacedust error: %v", err)
			}
		}()
	}
	if threadClient != nil {
		go syncThreadRoots(ctx, rdb, threadStore, threadClient)
		go func() {
			if err := threadClient.Run(ctx); err != nil && err != context.Canceled {
				log.Printf("spacedust-threads error: %v", err)
			}
		}()
	}
	go func() {
		for range time.Tick(threadSweepEvery) {
			sweepThreads(rdb, threadStore)
		}
	}()
	if jsClient != nil {
		go func() {
			if err := jsClient.Run(ctx); err != nil && err != context.Canceled {
				log.Printf("jetstream error: %v", err)
			}
		}()
	}
	if sdFailover != nil {
		go sdFailover.Run(15*time.Second, ctx.Done())
	}
	if threadFailover != nil {
		go threadFailover.Run(15*time.Second, ctx.Done())
	}

	srv := &http.Server{Addr: ":" + port, Handler: r}
	go func() {
		log.Printf("courier: HTTP server on :%s", port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http: %v", err)
		}
	}()

	// Graceful shutdown
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Println("shutting down...")
	cancel()
	if dispatcher != nil {
		dispatcher.Close()
	}
	close(badTokens)
	shutdownCtx, cancel2 := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel2()
	srv.Shutdown(shutdownCtx)
	reg.SaveCursor(context.Background(), 0)
}

func initPushDispatcher() *push.Dispatcher {
	apnsKeyPath := os.Getenv("APNS_KEY_PATH")
	apnsKeyData := os.Getenv("APNS_KEY_DATA")
	apnsKeyID := os.Getenv("APNS_KEY_ID")
	apnsTeamID := os.Getenv("APNS_TEAM_ID")
	fcmCredPath := os.Getenv("FCM_CREDENTIALS_PATH")
	fcmCredJSON := os.Getenv("FCM_CREDENTIALS_JSON")

	var apnsCfg *push.APNsConfig
	if (apnsKeyPath != "" || apnsKeyData != "") && apnsKeyID != "" && apnsTeamID != "" {
		apnsCfg = &push.APNsConfig{
			KeyPath:  apnsKeyPath,
			KeyData:  apnsKeyData,
			KeyID:    apnsKeyID,
			TeamID:   apnsTeamID,
			BundleID: env("APNS_BUNDLE_ID", "social.courier.app"),
			Sandbox:  os.Getenv("APNS_SANDBOX") == "true",
		}
		log.Println("apns: configured")
	}

	var fcmClient *messaging.Client
	var fcmApp *firebase.App
	var fcmErr error
	if fcmCredPath != "" {
		fcmApp, fcmErr = firebase.NewApp(context.Background(), nil, option.WithCredentialsFile(fcmCredPath))
	} else if fcmCredJSON != "" {
		fcmApp, fcmErr = firebase.NewApp(context.Background(), nil, option.WithCredentialsJSON([]byte(fcmCredJSON)))
	}
	if fcmApp != nil && fcmErr == nil {
		fcmClient, fcmErr = fcmApp.Messaging(context.Background())
		if fcmErr != nil {
			log.Printf("fcm: messaging error: %v (continuing without FCM)", fcmErr)
		} else {
			log.Println("fcm: configured")
		}
	} else if fcmCredPath != "" || fcmCredJSON != "" {
		log.Printf("fcm: init error: %v (continuing without FCM)", fcmErr)
	}

	// UnifiedPush (Web Push) needs only a VAPID key pair; generate one with
	// `go run ./cmd/vapidkeys`.
	var webPushCfg *push.WebPushConfig
	pub, priv := strings.TrimSpace(os.Getenv("VAPID_PUBLIC_KEY")), strings.TrimSpace(os.Getenv("VAPID_PRIVATE_KEY"))
	switch {
	case pub == "" && priv == "":
		// UnifiedPush not configured.
	case pub == "" || priv == "":
		log.Println("unifiedpush: only one of VAPID_PUBLIC_KEY / VAPID_PRIVATE_KEY is set (continuing without UnifiedPush)")
	default:
		if pub, priv, err := push.NormalizeVAPIDKeys(pub, priv); err != nil {
			log.Printf("unifiedpush: %v (continuing without UnifiedPush)", err)
		} else {
			webPushCfg = &push.WebPushConfig{
				VAPIDPublicKey:  pub,
				VAPIDPrivateKey: priv,
				Subscriber:      env("VAPID_SUBSCRIBER", "https://courier.social"),
			}
			log.Println("unifiedpush: configured")
		}
	}

	if apnsCfg == nil && fcmClient == nil && webPushCfg == nil {
		log.Println("push: no credentials configured, running without push dispatch")
		return nil
	}

	d, err := push.NewDispatcher(apnsCfg, fcmClient, webPushCfg, 10)
	if err != nil {
		log.Printf("push: dispatcher error: %v (continuing without push)", err)
		return nil
	}
	log.Println("push: dispatcher started with 10 workers")
	return d
}

func appNameFromCollection(collection string) string {
	prefixes := map[string]string{
		"sh.tangled":                 "Tangled",
		"community.lexicon.calendar": "Atmo",
		"com.whtwnd.blog":            "WhiteWind",
		"fyi.unravel.frontpage":      "Frontpage",
		"blue.pico":                  "Picosky",
		"events.smokesignal":         "Smoke Signal",
	}
	for prefix, name := range prefixes {
		if strings.HasPrefix(collection, prefix) {
			return name
		}
	}
	return ""
}

// appIcon is the URL of an app's square icon, served by this server (see
// internal/appicons), or its catalog favicon when it has no https URL.
func appIcon(app *registry.CatalogApp) string {
	if u := handlers.IconURL(publicAPIURL, app); u != "" {
		return u
	}
	return app.FaviconURL
}

// publicAPIURL is this server's public address.
var publicAPIURL = env("PUBLIC_API_URL", "https://api.courier.social")

// countable reports whether a notification's push reads well as "Alice and
// 14 others …": a reaction to a record, not a reply or quote with its own
// words.
func countable(t classifier.NotificationType) bool {
	switch t {
	case classifier.Like, classifier.Favorite, classifier.Repost, classifier.Star, classifier.Reaction:
		return true
	}
	return false
}

// countFor is how old a subject may be for its pushes to carry a count.
// Constellation's count is all-time: on an old post, "Alice and 2,999
// others" would read as if they'd all just happened.
const countFor = 48 * time.Hour

// addCount sets e.Count from the cached count of notif's kind of action on
// its subject, and refreshes that count in the background. It never waits
// on Constellation.
//
// It runs only for notifications the user wants (after preferences,
// per-app settings and blocks): a count is only for showing in a push or
// the inbox, so there's nothing to keep current otherwise.
func addCount(ctx context.Context, ac *counts.Counter, notif *classifier.Notification, e *EnrichedNotification) {
	if ac == nil || !countable(notif.Type) || !strings.HasPrefix(notif.SubjectURI, "at://") {
		return
	}
	// Only recent subjects, told by their TID record key; others (old, or
	// keys that aren't TIDs) get no count and cost no fetch.
	made, ok := counts.TIDTime(notif.SubjectURI[strings.LastIndex(notif.SubjectURI, "/")+1:])
	if !ok || time.Since(made) > countFor {
		return
	}
	source := notif.Source
	if source == "" {
		source = counts.Source(notif.Collection, notif.Record, notif.SubjectURI)
	}
	if source == "" {
		return
	}
	if n, ok := ac.Note(ctx, notif.SubjectURI, source, notif.URI, counts.Made(notif.URI, notif.Record)); ok {
		e.Count = n
	}
	ac.Refresh(notif.SubjectURI, source)
}

// who is the actor in a push: "Alice", or "Alice and 14 others" when count
// people (Alice included) have done the same.
func who(name string, count int) string {
	switch {
	case count == 2:
		return name + " and 1 other"
	case count > 2:
		return name + " and " + thousands(count-1) + " others"
	}
	return name
}

// thousands writes n with commas: 2999 → "2,999".
func thousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// quietPush reports whether a notification only says someone noticed you.
// Those arrive silently, without lighting the screen; replies, mentions and
// messages still interrupt.
func quietPush(t classifier.NotificationType) bool {
	switch t {
	case classifier.Like, classifier.Favorite, classifier.Repost, classifier.Follow,
		classifier.Star, classifier.Reaction, classifier.Subscription, classifier.Play,
		classifier.Recommend, classifier.Vote, classifier.Status:
		return true
	}
	return false
}

// pushThread groups notifications into one stack on the phone: everything
// about the same post together, and otherwise one stack per kind per app
// (all new followers, all of a publication's new posts).
// batchKey is what a push batches under (see pushbatch): likes, reposts
// and the like on one post together, follows to one account per app.
// Empty for a notification that always pushes on its own.
func batchKey(n *EnrichedNotification) string {
	switch n.Type {
	case classifier.Like, classifier.Favorite, classifier.Repost, classifier.Star, classifier.Reaction:
		if n.SubjectURI != "" && n.ThreadRoot == "" {
			return "subject|" + n.SubjectURI
		}
	case classifier.Follow, classifier.Subscription:
		return string(n.Type) + "|" + n.Collection
	}
	return ""
}

// batchNouns names each kind a batch update counts besides its own.
var batchNouns = map[string][2]string{
	string(classifier.Like):     {"like", "likes"},
	string(classifier.Favorite): {"favorite", "favorites"},
	string(classifier.Repost):   {"repost", "reposts"},
	string(classifier.Star):     {"star", "stars"},
	string(classifier.Reaction): {"reaction", "reactions"},
}

// withBatchExtras adds to a batch update's first line the other kinds the
// batch had: "Alice and 2 others liked your post · 1 repost".
func withBatchExtras(body string, main classifier.NotificationType, totals map[string]int) string {
	var extras []string
	for _, kind := range []string{"like", "favorite", "repost", "star", "reaction"} {
		n, noun := totals[kind], batchNouns[kind]
		if kind == string(main) || n == 0 {
			continue
		}
		if n == 1 {
			extras = append(extras, "1 "+noun[0])
		} else {
			extras = append(extras, thousands(n)+" "+noun[1])
		}
	}
	if len(extras) == 0 {
		return body
	}
	// On a line of their own after the first, which iOS shows as a
	// one-line title with no room to spare.
	extra := strings.Join(extras, " · ")
	first, rest, _ := strings.Cut(body, "\n")
	if rest == "" {
		return first + "\n" + extra
	}
	return first + "\n" + extra + "\n" + rest
}

func pushThread(n *EnrichedNotification) string {
	if n.ThreadRoot != "" {
		return n.ThreadRoot
	}
	if n.SubjectURI != "" {
		return n.SubjectURI
	}
	return string(n.Type) + ":" + n.Collection
}

// staleAfter is how old an event can be and still interrupt. Older ones (a
// replay after reconnecting, a backdated or imported record) are still kept
// in the history, without a push.
const staleAfter = 30 * time.Minute

// dedupTTL is how long a delivered notification is remembered: longer than
// the Spacedust standby's longest replay (failover.Supervisor.MaxReplay,
// 2h, plus its lead).
const dedupTTL = 3 * time.Hour

// recordTime is when a record says it was made: its createdAt, or a
// document's publishedAt. ok is false when it says neither.
func recordTime(record json.RawMessage) (t time.Time, ok bool) {
	if len(record) == 0 {
		return time.Time{}, false
	}
	var r struct {
		CreatedAt   string `json:"createdAt"`
		PublishedAt string `json:"publishedAt"`
	}
	if json.Unmarshal(record, &r) != nil {
		return time.Time{}, false
	}
	for _, v := range []string{r.CreatedAt, r.PublishedAt} {
		if v == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// summaryText says how many notifications a burst held back, and, with
// several accounts on the phone, for which one.
func summaryText(held int, handle string, severalAccounts bool) string {
	text := fmt.Sprintf("%d more notifications", held)
	if held == 1 {
		text = "1 more notification"
	}
	if severalAccounts && handle != "" {
		return text + " for @" + handle
	}
	return text + " in your inbox"
}

// archiveAfter is how old a record can be and still be a notification at
// all. Older ones (a blog importing its back catalogue, a backfill) would
// otherwise push the user's real notifications out of their history.
const archiveAfter = 24 * time.Hour

// archival reports whether a notification is too old to keep.
func archival(notif *classifier.Notification, now time.Time) bool {
	t, ok := recordTime(notif.Record)
	return ok && now.Sub(t) > archiveAfter
}

// stale reports whether a notification is too old to push.
func stale(notif *classifier.Notification, now time.Time) bool {
	t, ok := recordTime(notif.Record)
	return ok && now.Sub(t) > staleAfter
}

// pushAppName is the app the notification came from, as shown to the user.
func pushAppName(n *EnrichedNotification) string {
	if n.AppName != "" {
		return n.AppName
	}
	return appNameFromCollection(n.Collection)
}

// formatPush writes a push's title and body. A body's first line is "<who>
// <did what>", which iOS shows as a one-line title (two in the long-press
// view), so a long name is cut to leave room for what they did.
func formatPush(n *EnrichedNotification) (title, body string) {
	return pushText(n, shortenName(pushName(n), maxPushName))
}

// maxPushName is the most of a name a push's first line keeps.
const maxPushName = 24

func pushName(n *EnrichedNotification) string {
	name := n.FromHandle
	if n.FromName != "" {
		name = n.FromName
	}
	if name == "" {
		name = "Someone" // their profile couldn't be fetched
	}
	return name
}

func pushText(n *EnrichedNotification, name string) (title, body string) {
	appLabel := pushAppName(n)

	// Build title suffix: " from Bluesky", " from Tangled", etc.
	titleSuffix := ""
	if appLabel != "" {
		titleSuffix = " from " + appLabel
	}

	preview := ""
	if n.SubjectText != "" {
		preview = "\n" + n.SubjectText
	}
	if n.ContextText != "" {
		// Their words first, then what they answered: marked, so an
		// image-only reply's context can't read as theirs.
		preview += "\n↳ " + shorten(n.ContextText, 80)
	}

	noun := subjectNoun(n.SubjectURI)

	switch classifier.NotificationType(n.Type) {
	case classifier.Like:
		return "New Like" + titleSuffix, fmt.Sprintf("%s liked your %s%s", who(name, n.Count), noun, preview)
	case classifier.Favorite:
		return "New Favorite" + titleSuffix, fmt.Sprintf("%s favorited your %s%s", who(name, n.Count), noun, preview)
	case classifier.Reply:
		return "New Reply" + titleSuffix, fmt.Sprintf("%s replied to you%s", name, preview)
	case classifier.Comment:
		return "New Comment" + titleSuffix, fmt.Sprintf("%s commented on your %s%s", name, noun, preview)
	case classifier.Status:
		if n.SubjectText == "" {
			return "New Status" + titleSuffix, fmt.Sprintf("%s posted a status", name)
		}
		return name + "’s status", n.SubjectText
	case classifier.Live:
		// Not "New ... from": the app is where they're live.
		return "Live now", fmt.Sprintf("%s is live on %s%s", name, appLabel, preview)
	case classifier.Thread:
		if n.Count > 1 {
			return "In a thread you follow", fmt.Sprintf("%d new replies, latest from %s%s", n.Count, name, preview)
		}
		return "In a thread you follow", fmt.Sprintf("%s replied in a thread you follow%s", name, preview)
	case classifier.Repost:
		return "Reposted" + titleSuffix, fmt.Sprintf("%s reposted your %s%s", who(name, n.Count), noun, preview)
	case classifier.Follow:
		return "New Follower" + titleSuffix, fmt.Sprintf("%s followed you", who(name, n.Count))
	case classifier.Mention:
		return "Mentioned" + titleSuffix, fmt.Sprintf("%s mentioned you%s", name, preview)
	case classifier.Quote:
		return "Quoted" + titleSuffix, fmt.Sprintf("%s quoted your post%s", name, preview)
	case classifier.Star:
		return "New Star" + titleSuffix, fmt.Sprintf("%s starred your repo%s", who(name, n.Count), preview)
	case classifier.Reaction:
		return "New Reaction" + titleSuffix, fmt.Sprintf("%s reacted to your post%s", who(name, n.Count), preview)
	case classifier.Issue:
		return "New Issue" + titleSuffix, fmt.Sprintf("%s opened an issue%s", name, preview)
	case classifier.PullRequest:
		return "New PR" + titleSuffix, fmt.Sprintf("%s opened a pull request%s", name, preview)
	case classifier.RSVP:
		// SubjectText includes "going — Event Name" or "interested — Event Name"
		if n.SubjectText != "" && (strings.HasPrefix(n.SubjectText, "going") || strings.HasPrefix(n.SubjectText, "interested") || strings.HasPrefix(n.SubjectText, "not going")) {
			parts := strings.SplitN(n.SubjectText, " — ", 2)
			status := parts[0]
			eventPreview := ""
			if len(parts) > 1 {
				eventPreview = "\n" + parts[1]
			}
			return "New RSVP" + titleSuffix, fmt.Sprintf("%s is %s to your event%s", name, status, eventPreview)
		}
		return "New RSVP" + titleSuffix, fmt.Sprintf("%s RSVPed to your event%s", name, preview)
	case classifier.Subscription:
		return "New Subscriber" + titleSuffix, fmt.Sprintf("%s subscribed to your publication", who(name, n.Count))
	case classifier.Play:
		return "New Play" + titleSuffix, fmt.Sprintf("%s played your track%s", name, preview)
	case classifier.Recommend:
		return "New Recommend" + titleSuffix, fmt.Sprintf("%s recommended your post%s", name, preview)
	case classifier.Vote:
		return "New Vote" + titleSuffix, fmt.Sprintf("%s voted on your poll%s", name, preview)
	case classifier.Invite:
		if strings.Contains(n.Collection, "collaborator") {
			return "New Invite" + titleSuffix, fmt.Sprintf("%s added you as a collaborator%s", name, preview)
		}
		return "New Invite" + titleSuffix, fmt.Sprintf("%s invited you%s", name, preview)
	case classifier.BlogPost:
		return "New Post" + titleSuffix, fmt.Sprintf("%s published a new post%s", name, preview)
	default:
		if appLabel == "" {
			appLabel = collectionShortName(n.Collection)
		}
		// Pushes relayed from apps (e.g. a Colibri message) carry their text
		// here; show it rather than an empty-looking notification.
		return appLabel, fmt.Sprintf("%s interacted with your content on %s%s", name, appLabel, preview)
	}
}

func wantsNotification(prefs registry.Preferences, t classifier.NotificationType) bool {
	switch t {
	case classifier.Like, classifier.Favorite, classifier.Star, classifier.Reaction:
		return prefs.Likes
	case classifier.Reply, classifier.Comment:
		return prefs.Replies
	case classifier.Status:
		return true // the app's own on/off switch is the choice
	case classifier.Live:
		return true // chosen in the live stream settings
	case classifier.Repost:
		return prefs.Reposts
	case classifier.Follow, classifier.Subscription:
		return prefs.Follows
	case classifier.Mention:
		return prefs.Mentions
	case classifier.Quote:
		return prefs.Quotes
	case classifier.BlogPost:
		return true // blog posts are controlled by per-blog toggles, not type preferences
	case classifier.Thread:
		return true // following a thread is the choice; silencing it undoes it
	case classifier.Issue, classifier.PullRequest, classifier.RSVP, classifier.Play, classifier.Recommend, classifier.Vote, classifier.Generic:
		return prefs.Generic
	}
	return false
}

type EnrichedNotification struct {
	Type        classifier.NotificationType `json:"type"`
	FromDID     string                      `json:"fromDid"`
	ForDID      string                      `json:"forDid"`
	Collection  string                      `json:"collection"`
	URI         string                      `json:"uri"`
	SubjectURI  string                      `json:"subjectUri,omitempty"`
	DeepLink    string                      `json:"deepLink,omitempty"`
	FromHandle  string                      `json:"fromHandle,omitempty"`
	FromName    string                      `json:"fromName,omitempty"`
	FromAvatar  string                      `json:"fromAvatar,omitempty"`
	AppName     string                      `json:"appName,omitempty"`
	AppFavicon  string                      `json:"appFavicon,omitempty"`
	SubjectText string                      `json:"subjectText,omitempty"`
	// Image stands for the notification beside it, where the app's icon
	// would be: a status's custom emoji (a bufo).
	Image string `json:"image,omitempty"`
	// ContextText is what a reply answered or a quote quoted (usually
	// yours), when SubjectText is their words.
	ContextText string `json:"contextText,omitempty"`
	CreatedAt   string `json:"createdAt"`
	// Count is how many people (this one included) did the same to the
	// subject, when known; see addCount.
	Count int `json:"count,omitempty"`
	// Incomplete names details a service failed to give ("profile",
	// "text"); see hydrate.go.
	Incomplete []string `json:"incomplete,omitempty"`
	// Missed marks one found by catch-up after an outage: never pushed.
	Missed bool `json:"missed,omitempty"`
	// ThreadRoot is the followed thread a "thread" notification is in;
	// with Count > 1 the row stands for that many replies in a row.
	ThreadRoot string `json:"threadRoot,omitempty"`
	// ViaRepost: of their repost, not their post (Bluesky's settings tell
	// the two apart).
	ViaRepost bool `json:"viaRepost,omitempty"`
}

// enrichBudget is the most enrichment may delay a push. Whatever isn't
// fetched in time (a profile, the post's text, a deep link) is left out;
// the push goes without it.
const enrichBudget = 1500 * time.Millisecond

// enrichNotification adds who it's from, the app, the text it's about and
// where it opens. profile may be given (the Bluesky fetch has it); otherwise
// it's fetched with hyd. The fetches run in parallel, bounded by ctx.
func enrichNotification(ctx context.Context, notif *classifier.Notification, profile *hydrator.ActorProfile, hyd *hydrator.Hydrator, lr *resolver.Resolver, reg *registry.Registry, ac *counts.Counter) *EnrichedNotification {
	e := &EnrichedNotification{
		Type:       notif.Type,
		FromDID:    notif.FromDID,
		ForDID:     notif.ForDID,
		Collection: notif.Collection,
		URI:        notif.URI,
		SubjectURI: notif.SubjectURI,
		ViaRepost:  notif.ViaRepost,
		CreatedAt:  time.Now().UTC().Format(time.RFC3339),
	}
	var wg sync.WaitGroup
	// What a failed or slow service left out, for the sweep or the app's
	// "Load details" to fill in; not what doesn't exist (a deleted post,
	// a taken-down profile).
	var profileMissing, textMissing bool
	if profile == nil && hyd != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := hyd.GetProfile(ctx, notif.FromDID)
			profile = p
			profileMissing = p == nil && svc.Unreachable(err)
		}()
	}
	var subjectText, deepLink string
	// Resolve app name from user's preferred apps, then catalog
	if reg != nil {
		// Check user's preferred app for this collection
		preferredURL := reg.GetPreferredAppURL(ctx, notif.ForDID, notif.Collection)
		if preferredURL != "" {
			for _, app := range registry.CatalogAll() {
				if app.AppURL == preferredURL {
					e.AppName = app.AppName
					e.AppFavicon = appIcon(&app)
					break
				}
			}
		}
		// Fall back to catalog match
		if e.AppName == "" {
			catalogMap := registry.CatalogByCollection()
			if app := registry.MatchApp(notif.Collection, catalogMap); app != nil {
				e.AppName = app.AppName
				e.AppFavicon = appIcon(app)
			}
		}
	}

	// The app a subscription's publication lives on, when the record names none.
	var siteApp *registry.CatalogApp

	// Fetch subject text preview (what was liked/replied to)
	var contextText string
	var contextMissing bool
	if lr != nil {
		textURI := ""
		switch {
		case theirWords(notif):
			// Their words, not your post: what they replied, quoted or
			// mentioned you with. From the event when it came with the
			// record (an image-only post has no text: nothing to fetch);
			// fetched otherwise (Spacedust sends only the link). If that
			// fails, no preview: your own post would read as theirs.
			if len(notif.Record) > 0 {
				subjectText = lr.RecordText(ctx, notif.Collection, notif.Record)
			} else {
				textURI = notif.URI
			}
			// And what they replied to or quoted, as context (a mention
			// has none: its subject is you).
			if strings.HasPrefix(notif.SubjectURI, "at://") {
				wg.Add(1)
				go func() {
					defer wg.Done()
					text, err := lr.FetchRecordTextErr(ctx, notif.SubjectURI)
					contextText, contextMissing = text, err != nil
				}()
			}
		case notif.Type == classifier.Invite && notif.SubjectURI == "":
			// Invited by DID: the invite itself says to what (an event).
			if len(notif.Record) > 0 {
				subjectText = lr.RecordText(ctx, notif.Collection, notif.Record)
			} else {
				textURI = notif.URI
			}
		case notif.Type == classifier.BlogPost:
			// Blog posts: the document IS the content — fetch title from the notification's own URI
			textURI = notif.URI
		case e.AppName == "" && notif.Type == classifier.Subscription && strings.HasPrefix(notif.SubjectURI, "at://"):
			// A record that names no app (standard.site's subscription,
			// which Leaflet and pckt both write): the publication it's to
			// does, by where it lives. One fetch for its name and its app.
			wg.Add(1)
			go func() {
				defer wg.Done()
				rec, err := lr.FetchRecordErr(ctx, notif.SubjectURI)
				if rec == nil {
					textMissing = err != nil
					return
				}
				if parsed, perr := resolver.ParseATURI(notif.SubjectURI); perr == nil {
					subjectText = lr.TextOf(ctx, parsed.Collection, rec)
				}
				if site, _ := rec["url"].(string); site != "" {
					siteApp = registry.MatchAppBySite(site)
				}
			}()
		case notif.SubjectURI != "":
			textURI = notif.SubjectURI
		}
		if textURI != "" {
			wg.Add(1)
			go func() {
				defer wg.Done()
				text, err := lr.FetchRecordTextErr(ctx, textURI)
				subjectText, textMissing = text, err != nil
			}()
		}
	}

	// Resolve deep link
	// For interaction records (recommend, comment, star, reaction, rsvp), resolve using
	// the notification's own URI so the deep link goes to the source app, not the subject's app.
	// For content records (reply, quote, mention), use subjectURI to link to the content.
	if lr != nil {
		linkURI := notif.URI
		switch notif.Type {
		case classifier.Reply, classifier.Comment, classifier.Quote, classifier.Mention, classifier.Repost, classifier.Like, classifier.Favorite, classifier.Thread:
			// A Bluesky reply, quote or mention opens their post, which
			// is what the push shows; the rest open what they acted on.
			if notif.SubjectURI != "" && !theirPost(notif) {
				linkURI = notif.SubjectURI
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			link := lr.ResolveDeepLink(ctx, linkURI)

			// Override deep link domain with preferred app if user chose a different client
			// Skip for blog posts — their deep link comes from the document's own site field
			if reg != nil && notif.Type != classifier.BlogPost {
				preferredURL := reg.GetPreferredAppURL(ctx, notif.ForDID, notif.Collection)
				if preferredURL != "" && link != "" {
					// Replace the base URL domain with the preferred app's domain
					// e.g., bsky.app → graysky.app for app.bsky notifications
					link = replaceDeepLinkDomain(link, preferredURL)
				}
			}
			deepLink = link
		}()
	}

	wg.Wait()
	if siteApp != nil && e.AppName == "" {
		e.AppName = siteApp.AppName
		e.AppFavicon = appIcon(siteApp)
	}
	if profile != nil {
		e.FromHandle = profile.Handle
		e.FromName = profile.DisplayName
		e.FromAvatar = profile.Avatar
	}
	e.SubjectText = subjectText
	e.ContextText = contextText
	if notif.Type == classifier.Status {
		var rec struct {
			Emoji string `json:"emoji"`
		}
		if json.Unmarshal(notif.Record, &rec) == nil {
			e.Image = resolver.StatusEmojiImage(rec.Emoji)
		}
	}
	e.DeepLink = deepLink
	if profileMissing {
		e.Incomplete = append(e.Incomplete, missingProfile)
	}
	if textMissing || contextMissing {
		e.Incomplete = append(e.Incomplete, missingText)
	}
	addCount(ctx, ac, notif, e)
	return e
}

// shorten cuts s to max characters (runes), with an ellipsis.
func shorten(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return strings.TrimSpace(string(r[:max-1])) + "…"
}

// shortenName is shorten for a display name: the cut steps back rather
// than split an emoji made of several (a flag, a family, a skin tone),
// or a letter from its accent or vowel sign.
func shortenName(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	k := max - 1
	for k > 0 && (joins(r[k]) || r[k-1] == '\u200d') {
		k--
	}
	// Flags are pairs of regional indicators: an odd run ends mid-flag.
	run := 0
	for i := k - 1; i >= 0 && regional(r[i]); i-- {
		run++
	}
	if run%2 == 1 {
		k--
	}
	return strings.TrimSpace(string(r[:k])) + "…"
}

// joins reports whether r belongs to the character before it.
func joins(r rune) bool {
	return r == '\u200d' || (r >= 0xFE00 && r <= 0xFE0F) || (r >= 0x1F3FB && r <= 0x1F3FF) ||
		(r >= 0xE0020 && r <= 0xE007F) || unicode.In(r, unicode.Mn, unicode.Mc, unicode.Me)
}

func regional(r rune) bool { return r >= 0x1F1E6 && r <= 0x1F1FF }

// theirWords reports whether the push shows what someone wrote to you, with
// what it answered as context: a reply in any app (a comment on your photo,
// issue or post), and a Bluesky quote or mention.
func theirWords(n *classifier.Notification) bool {
	switch n.Type {
	case classifier.Reply, classifier.Comment, classifier.Mention, classifier.Quote, classifier.Status, classifier.Live:
		return true // their reply, comment or status, or the post naming you
	}
	return theirPost(n)
}

// theirPost reports whether the push is about a Bluesky post someone wrote
// to you (a reply, quote or mention): it opens their post. Other apps'
// comments open what was commented on, where the app shows the comment
// (their own record often links only to their profile).
func theirPost(n *classifier.Notification) bool {
	switch n.Type {
	case classifier.Reply, classifier.Comment, classifier.Quote, classifier.Mention, classifier.Thread:
		return n.Collection == "app.bsky.feed.post" || ownPage[n.Collection]
	}
	return false
}

// ownPage lists other apps' collections whose records have a page of their
// own, where the app shows them: a pckt note (a reply or comment), a
// Leaflet reply (a post of its own), a post that mentions you.
var ownPage = map[string]bool{
	"blog.pckt.mini.post":            true,
	"pub.leaflet.interactions.reply": true,
	"pub.leaflet.document":           true,
	"site.standard.document":         true,
}

func replaceDeepLinkDomain(deepLink, preferredAppURL string) string {
	// Simple domain swap: if deep link is https://bsky.app/profile/...
	// and preferred is https://graysky.app, replace the domain
	// This is a best-effort — not all apps have compatible URL structures
	dlParsed, err1 := url.Parse(deepLink)
	prefParsed, err2 := url.Parse(preferredAppURL)
	if err1 != nil || err2 != nil {
		return deepLink
	}
	if dlParsed.Host != prefParsed.Host {
		dlParsed.Host = prefParsed.Host
		return dlParsed.String()
	}
	return deepLink
}

func subjectNoun(subjectURI string) string {
	// Specific overrides for compound or non-obvious nouns
	switch {
	case strings.Contains(subjectURI, "repo.issue"):
		return "issue"
	case strings.Contains(subjectURI, "repo.pull"):
		return "pull request"
	case strings.Contains(subjectURI, "calendar.event"):
		return "event"
	case strings.Contains(subjectURI, "document"), strings.Contains(subjectURI, "blog"), strings.Contains(subjectURI, "entry"):
		return "post"
	}

	// Extract the last segment of the collection from the AT URI as the noun.
	// e.g., "at://did/social.arabica.alpha.recipe/rkey" → "recipe"
	// e.g., "at://did/social.grain.photo/rkey" → "photo"
	if strings.HasPrefix(subjectURI, "at://") {
		parts := strings.SplitN(strings.TrimPrefix(subjectURI, "at://"), "/", 3)
		if len(parts) >= 2 {
			collection := parts[1]
			segments := strings.Split(collection, ".")
			noun := segments[len(segments)-1]
			// Skip generic collection names that don't make good nouns
			switch noun {
			case "feed", "graph", "interactions", "app", "social", "alpha", "dev":
				return "post"
			default:
				return noun
			}
		}
	}

	return "post"
}

func collectionShortName(collection string) string {
	parts := strings.Split(collection, ".")
	if len(parts) >= 2 {
		return strings.Join(parts[len(parts)-2:], ".")
	}
	return collection
}

// standbyCollections is what a Jetstream standby must read to cover
// Spacedust: the collections of its link sources ("collection:path") that
// the main Jetstream subscription doesn't already read.
func standbyCollections(spacedustSources, mainJetstream []string) []string {
	have := make(map[string]bool, len(mainJetstream))
	for _, c := range mainJetstream {
		have[c] = true
	}
	var out []string
	for _, src := range spacedustSources {
		col, _, _ := strings.Cut(src, ":")
		if col == "" || have[col] {
			continue
		}
		have[col] = true
		out = append(out, col)
	}
	return out
}

// envList splits a comma-separated variable, or returns fallback if unset.
func envList(key string, fallback ...string) []string {
	var out []string
	for _, v := range strings.Split(os.Getenv(key), ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return fallback
	}
	return out
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// webPushKeys returns the device's Web Push keys when it receives
// notifications through UnifiedPush, nil otherwise.
func webPushKeys(d registry.Device) *push.WebPushKeys {
	if d.Platform != push.PlatformUnifiedPush {
		return nil
	}
	return &push.WebPushKeys{P256dh: d.P256dh, Auth: d.Auth}
}

// redactingLogFormatter keeps bearer secrets in URL paths out of request logs.
// An inbound Web Push path (/inbound/webpush/{id}) is a capability: anyone
// who knows it can attempt pushes to that subscription.
type redactingLogFormatter struct{ next middleware.LogFormatter }

func (f redactingLogFormatter) NewLogEntry(r *http.Request) middleware.LogEntry {
	if strings.HasPrefix(r.URL.Path, "/inbound/webpush/") {
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/inbound/webpush/[redacted]"
		r2.URL.RawPath = ""
		r2.RequestURI = r2.URL.Path
		return f.next.NewLogEntry(r2)
	}
	return f.next.NewLogEntry(r)
}

// clientIPKey rate-limits by the phone's address, not the proxy's. Fly's
// proxy sets Fly-Client-IP (and replaces any the client sent); elsewhere
// RemoteAddr is the client. Headers a client can set itself (X-Real-IP,
// True-Client-IP) aren't trusted.
func clientIPKey(r *http.Request) (string, error) {
	if ip := strings.TrimSpace(r.Header.Get("Fly-Client-IP")); ip != "" && os.Getenv("FLY_APP_NAME") != "" {
		return ip, nil
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr, nil
	}
	return host, nil
}

// publicStatusCORS lets any page read /status: it's public and needs no
// credentials, and the status page's backup lives outside courier.social
// (anyone can build on it too). It runs before the rate limit, so a 429
// is readable as well. courier.social already got its own origin from the
// CORS middleware.
func publicStatusCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/status" && w.Header().Get("Access-Control-Allow-Origin") == "" {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}
		next.ServeHTTP(w, r)
	})
}

// routeToOwner points a Spacedust link to an alias (a Tangled repo's own
// DID) at the alias's watched owner, with the record declaring it (the
// repo) as the subject when the link named the alias itself.
func routeToOwner(n *classifier.Notification, route func(did string) (owner, subject string, ok bool)) {
	owner, subject, ok := route(n.ForDID)
	if !ok || owner == n.ForDID {
		return
	}
	if n.SubjectURI == n.ForDID {
		n.SubjectURI = subject
	}
	n.ForDID = owner
}
