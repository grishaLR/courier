# Courier

**One notification inbox for the whole ATmosphere.**

Courier ([courier.social](https://courier.social)) is a push-notification service for the [AT Protocol](https://atproto.com) ecosystem. Bluesky, Tangled, Grain, Smoke Signal, Leaflet and every other ATProto app write records into the same network. Courier watches that network and tells you when someone interacts with you, whichever app they used: likes, replies, follows, mentions, RSVPs, stars, new posts from blogs you subscribe to, and so on.

Sign in with your ATProto handle (OAuth). Courier then delivers notifications to the iOS or Android app over WebSocket while it's open, and through APNs, FCM or UnifiedPush when it isn't. Tapping a notification deep-links into the app it came from.

The repo also contains the **ATmosphere App Catalog**, a crowdsourced directory of ATProto apps that maps record collections (NSIDs) to the apps that own them. Courier uses it to label notifications and build deep links. It's published at courier.social.

## How it works

```
 SOURCES                                      PIPELINE                                DELIVERY

 Spacedust ────── likes, replies, follows… ┐
                  in every app, as links   │
 Jetstream ────── blog posts, blocks,      │
                  apps Spacedust misses    │
 Spacedust ────── replies in threads       │
 (threads)        you follow               ├─▶ classify ─▶ filter ─▶ hydrate ─▶ dedup ─┬─▶ WebSocket (app open)
 Bluesky ──────── your own notifications,  │              (labels,      │      (Redis) ├─▶ APNs (iOS)
                  if you allowed it        │               blocks,      │              ├─▶ FCM (Android)
 Apps ─────────── private apps that push   │               prefs)       │              └─▶ UnifiedPush (Android
                  to Courier (Colibri)     │                            │                   without Google)
 Constellation ── what you missed while    │                            ▼
                  Courier was down         ┘               Bluesky API, then Slingshot, then the PDS
```

- **Spacedust** ([microcosm](https://spacedust.microcosm.blue)) is the main source. It streams *links*: a like, reply or follow in any app that points at a Courier user. The streams to watch come from the app catalog.
- **Jetstream** carries what links can't: new posts from blogs you subscribe to, Bluesky blocks, and records Spacedust doesn't index.
- A **second Spacedust stream** watches the threads you follow, by their first post.
- **Bluesky's own notifications** are read every few minutes for people who allowed it at sign-in.
- **Apps with private data**, like Colibri, push to Courier directly once you connect them in the app.
- **Constellation** ([microcosm](https://constellation.microcosm.blue)) answers "what linked to you, and when". Catch-up uses it to find what Courier missed while it was down, and it gives the counts in "Alice and 14 others".
- **Details** come from Bluesky's API, with [Slingshot](https://slingshot.microcosm.blue) (microcosm's record and identity cache) and then the person's PDS as fallbacks.
- **Notification types are inferred, not hardcoded.** The type comes from the collection name (`*.like` → Like, `*.follow` → Follow, …) together with the app catalog, so new apps mostly work without code changes.
- **Several server instances can run at once.** Redis `SETNX` dedup keeps a notification from arriving twice, even when two sources see it.

### When something is down

An outage should mean less detail in a push, never a late or missing one.

- **Spacedust drops:** it can't replay, so a standby Jetstream subscription starts from the moment it dropped and covers its collections until it's back. The threads stream has its own posts-only Jetstream backup.
- **Jetstream drops:** Courier resumes from its saved cursor, moving through 15 public instances from several operators (Bluesky, microcosm, firehose.stream, Eurosky, waow.tech).
- **Courier itself was down:** catch-up asks Constellation what linked to you in that window. It fills your inbox, marked "While Courier wasn't listening", without pushing old news. Bluesky's own notifications cover the same gap for people who allowed them.
- **Details can't load:** each outside service has a time limit and a breaker. Profiles come from Bluesky's API, then Slingshot; records from Slingshot, then the PDS. If all fail, the push goes out anyway and the inbox fills in the rest when the service is back, or when you tap "Load details".
- **What's up right now:** `/status` reports every source and fallback, and the apps show a banner when delivery is affected.

## Repository layout

| Path | What it is |
|---|---|
| `cmd/server/` | Go entry point: wires up firehose consumers, the pipeline and the HTTP server |
| `api/handlers/` | HTTP + WebSocket handlers (auth, OAuth, catalog, apps, blogs, notifications) |
| `internal/jetstream`, `internal/spacedust` | Stream clients (Jetstream with cursor persistence) |
| `internal/failover`, `internal/catchup` | Jetstream standby while Spacedust is down; catch-up through Constellation |
| `internal/bskynotif`, `internal/inbound` | Bluesky's own notifications; pushes from apps like Colibri |
| `internal/threads` | Followed threads |
| `internal/status` | `/status`: health of every source |
| `internal/classifier` | Decides whether an event is a notification for a watched user |
| `internal/hydrator` | Fetches profiles and record content for rich notifications |
| `internal/moderation` | Label-based sender filtering |
| `internal/push` | APNs and FCM delivery |
| `internal/registry` | User registry, preferences, app catalog |
| `internal/resolver` | Resolves `at://` URIs to web deep links |
| `internal/oauth`, `internal/auth` | ATProto OAuth (DPoP/PAR/PKCE) and signature-challenge auth |
| `internal/subscriptions` | Blog subscriptions (`site.standard.*`) |
| `ios/Courier/` | Native iOS app (SwiftUI) + Notification Service Extension for rich pushes |
| `android/` | Native Android app (Kotlin, Jetpack Compose, FCM) |
| `web/` | Astro site for courier.social: app catalog, privacy, terms |
| `web/public/app_catalog.json` | The app catalog data (also bundled into the server image) |

## Running locally

### Server

Requirements: Go (see `go.mod`) and Redis.

```sh
redis-server &                 # or: docker run -p 6379:6379 redis
go run ./cmd/server            # listens on :8080
```

Push delivery is optional. Without APNs/FCM credentials the server still runs and delivers over WebSocket.

| Variable | Default | Purpose |
|---|---|---|
| `REDIS_URL` | `localhost:6379` | Redis address |
| `PORT` | `8080` | HTTP port |
| `BASE_URL` | `https://courier.social` | Public URL used for OAuth client metadata/callbacks |
| `JETSTREAM_URL` | 15 public instances | Jetstream endpoints, comma-separated, tried in order |
| `SPACEDUST_URL` | `wss://spacedust.microcosm.blue/subscribe` | Spacedust endpoints, comma-separated |
| `USE_SPACEDUST` | `true` | Enable the Spacedust consumer |
| `SPACEDUST_INSTANT` | — | `true` to skip Spacedust's delay buffer |
| `BSKY_API_URL` | `https://public.api.bsky.app` | AppView used for profile hydration |
| `SLINGSHOT_URL` | `https://slingshot.microcosm.blue` | Record and identity cache; `off` to skip |
| `CONSTELLATION_URL` | `https://constellation.microcosm.blue` | Backlinks for catch-up and counts; `off` to skip |
| `GRANT_KEY` | — | Encrypts Bluesky notification grants; without it, Bluesky's own notifications aren't read |
| `SWEEP_ENABLED` | — | `1` lets the daily stale-account sweep sign out dead devices and delete abandoned accounts; `approve` does only what an admin approves from the report's push (long-press, Remove); otherwise it only reports |
| `ADMIN_DIDS` | — | Comma-separated accounts that get a push when the sweep's list changes, and may approve it |
| `CATALOG_PATH` | `web/public/app_catalog.json` | App catalog file to seed from |
| `APNS_KEY_PATH` / `APNS_KEY_DATA` | — | APNs `.p8` key, as a file path or inline |
| `APNS_KEY_ID`, `APNS_TEAM_ID` | — | APNs key identifiers |
| `APNS_BUNDLE_ID` | `social.courier.app` | iOS bundle ID |
| `APNS_SANDBOX` | — | `true` for development builds (TestFlight/App Store use production) |
| `FCM_CREDENTIALS_PATH` / `FCM_CREDENTIALS_JSON` | — | Firebase service-account credentials |
| `VAPID_PUBLIC_KEY`, `VAPID_PRIVATE_KEY` | — | Enables UnifiedPush (Web Push) delivery for Android devices without Google Play services. Generate with `go run ./cmd/vapidkeys`; keep stable |
| `VAPID_SUBSCRIBER` | `https://courier.social` | Contact URL or e-mail in the VAPID token |

### iOS

Open `ios/Courier/Courier.xcodeproj` in Xcode, select your own development team, and run. Push notifications need a real device and an APNs key that matches your bundle ID.

### Android

Open `android/` in Android Studio. You need your own `app/google-services.json` from a Firebase project. Release signing reads from `local.properties`.

### Web

```sh
cd web
npm install
npm run dev        # http://localhost:4321
```

## Deployment

- **API**: `api.courier.social` on [Fly.io](https://fly.io) (`fly.toml`, `Dockerfile`). Set secrets with `fly secrets set`.
- **Web**: `courier.social` on Vercel, built from `web/`.

## Status

The iOS app is in TestFlight. The Android app is on Google Play, and on [GitHub Releases](https://github.com/grishaLR/courier/releases) as an APK for phones without Google; those get pushes through UnifiedPush.

## License

[MIT](LICENSE)
