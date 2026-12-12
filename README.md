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
