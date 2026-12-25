# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Commands

```bash
go build ./cmd/klistr          # Build binary
go test ./...                  # Run all tests
go test ./internal/ap/...      # Run tests in a specific package
go build -ldflags="-w -s" ./cmd/klistr  # Production build (smaller binary)
docker compose up -d           # Run with Docker
```

Required environment before running:
```bash
export NOSTR_PRIVATE_KEY=<your hex private key>
export NOSTR_USERNAME=alice          # defaults to first 8 chars of pubkey
export LOCAL_DOMAIN=https://your-domain.com
./klistr
```

Optional environment variables:
```bash
# Profile metadata — all also editable via /web admin UI (persisted in DB, no restart needed)
NOSTR_DISPLAY_NAME=<full name>
NOSTR_SUMMARY=<bio>
NOSTR_PICTURE=<profile picture URL>
NOSTR_BANNER=<banner image URL>

# Relay config — fully managed via /web admin UI; DB value overrides this env var on startup
# You can omit this entirely once relays are configured in the admin UI
NOSTR_RELAY=wss://relay1.example.com,wss://relay2.example.com

# Bluesky bridge (optional — both must be set to enable; restart required to change)
BSKY_IDENTIFIER=user.bsky.social    # Bluesky handle or DID
BSKY_APP_PASSWORD=xxxx-xxxx-xxxx-xxxx  # Bluesky app password (Settings → App Passwords)
BSKY_BRIDGE_TIMELINE=false          # Bridge posts from followed Bluesky accounts into Nostr (default: true)
                                    # Set to false to receive only interactions targeting you (likes, replies, reposts)
BSKY_PDS_URL=https://bsky.social    # Custom PDS endpoint (default: https://bsky.social; third-party PDS only)

# Web admin UI (optional — omit to disable /web entirely)
WEB_ADMIN=<password>            # Enables /web admin dashboard; HTTP Basic Auth password

# Other — all also editable via /web admin UI
LOG_LEVEL=info|debug            # slog structured output level
EXTERNAL_BASE_URL=https://njump.me  # Base URL for Nostr links
SIGN_FETCH=true                 # Sign outbound AP requests (default: true)
ZAP_PUBKEY=<hex>                # Optional Lightning zap split recipient
ZAP_SPLIT=0.1                   # Zap split percentage (default 10%)
SHOW_SOURCE_LINK=true           # Append original post URL (🔗) at the bottom of bridged notes (default: false)

# Performance tuning (rarely need changing)
RESYNC_INTERVAL=24h             # How often AP actor profiles are re-fetched (default: 24h)
AP_CACHE_TTL=1h                 # TTL for AP object/WebFinger in-memory caches (default: 1h)
BSKY_POLL_INTERVAL=30s          # How often Bluesky notifications/timeline are polled (default: 30s)
AP_FEDERATION_CONCURRENCY=10    # Max concurrent outbound AP HTTP delivery requests (default: 10)
RELAY_CB_THRESHOLD=3            # Relay publish failures before circuit breaker opens (default: 3)
```

## Architecture

klistr is a single-user personal bridge between Nostr and ActivityPub (Fediverse) and optionally Bluesky (AT Protocol). It runs as a single binary, acting as an **ActivityPub server** and a **Nostr client** simultaneously — bridging one Nostr identity to one AP actor.

### Data Flow

```
AP (Mastodon etc.)  →  POST /inbox  →  ap.Handler  →  Nostr relay (publish event)
Nostr relay (author filter)  →  nostr.Handler  →  ap.Federator  →  AP inboxes (HTTP POST)
Nostr relay (author filter)  →  nostr.Handler  →  bsky.Poster  →  Bluesky XRPC POST
Bluesky notifications poll (30s)  →  bsky.Poller  →  nostr.Publisher  →  relays
```

### Outbox Queue (At-Least-Once Delivery)

All outbound deliveries (AP federation, Nostr relay publish, Bluesky XRPC) flow through a persistent outbox queue backed by the same SQLite/PostgreSQL database. The `outbox` table stores serialized payloads with priority lanes and exponential backoff retry.

```
Event → Handler → outbox.Enqueue(dest_type, dest_url, payload, priority)
                   ↓ (returns immediately)
Worker Pool → Claim → Deliver → Complete | Fail+Retry | Dead-Letter
```

There is no direct delivery path: `Federator.Federate`, `Publisher.Publish` and `bsky.Poster.Handle` only enqueue, and each requires its `Enqueuer` to be set (a nil one drops the item with a warning or error). The workers registered in `cmd/klistr/main.go` do the actual HTTP/relay/XRPC calls.

**Priority lanes:** 0=real-time (replies, likes, follows), 1=normal (posts), 2=background (resyncs).
**Backoff:** immediate → 5s → 30s → 2m → 10m → 1h → dead letter.
**Workers:** AP (default 10), Relay (default 5), Bluesky (1).
**Admin UI:** `/web/api/outbox/stats`, `/web/api/outbox/dead`, `POST /web/api/outbox/retry`.

### Package Overview

- **`cmd/klistr/`** — Entry point. Wires all components together: loads config, opens DB, initializes RSA keys, creates handlers, starts relay pool, optional Bluesky bridge, and HTTP server.
- **`internal/config/`** — Environment variable configuration. `config.Load()` exits on missing `NOSTR_PRIVATE_KEY`. Derives `NostrPublicKey` automatically. `BskyEnabled()` returns true when both `BSKY_IDENTIFIER` and `BSKY_APP_PASSWORD` are set. `ShowSourceLink bool` is set from `SHOW_SOURCE_LINK` env var. Eight settings (`ShowSourceLink`, `NostrDisplayName`, `NostrSummary`, `NostrPicture`, `NostrBanner`, `ExternalBaseURL`, `ZapPubkey`, `ZapSplit`) are KV-overrideable: `cmd/klistr/main.go` reads `setting_*` keys from the DB after `store.Migrate()` and overwrites the corresponding `cfg` fields, so admin-UI changes survive restarts and Docker container recreation.
- **`internal/db/`** — Database layer (`db.Store`). Supports SQLite (default, WAL mode) and PostgreSQL. Seven tables: `objects` (AP/AT↔Nostr event ID), `follows`, `actor_inboxes` (remote actor URL → inbox/shared inbox, so fan-out reads inboxes from the DB instead of re-fetching every follower's actor; records older than 7 days are refreshed, and dropped when a delivery fails permanently), `actor_keys` (derived Nostr pubkey → AP actor URL, for NIP-05 lookups during kind-3 processing), `kv` (key-value store for persistent state like the Bluesky last-seen timestamp), `audit_log`, `outbox` (persistent delivery queue with priority lanes and retry backoff). Uses `sync.Map` caches to reduce DB round-trips. Queries are written once with `?` placeholders and passed through `rebind()` / `db.Rebind(driver, q)`, which converts them to `$n` for PostgreSQL. `Stats(followedID)` returns per-bridge counts: `FediverseObjects` (`ap_id LIKE 'http%'`), `BskyObjects` (`ap_id LIKE 'at://%'`), `TotalObjects`, `FollowerCount`, `ActorKeyCount`, and `BskyLastSeen` (from kv). `GetAPFollowing(followerID)` returns only AP follows (`followed_id LIKE 'http%'`); `GetBskyFollowing(followerID)` returns only Bluesky follows (`followed_id LIKE 'bsky:%'`). Bluesky follows are stored as `bsky:<did>` with associated kv keys `bsky_follow_<did>` (rkey for deletion) and `bsky_follow_handle_<did>` (display handle).
- **`internal/ap/`** — ActivityPub logic:
  - `transmute.go` — Converts Nostr events → AP objects (`ToActor`, `ToNote`, `ToAnnounce`, `ToLike`, etc.) and builds AP activities (`BuildCreate`, `BuildUpdate`, `BuildFollow`, `BuildAccept`). Uses `TransmuteContext` (holds `LocalDomain`, `LocalActorURL`, `PublicKeyPem`, an object-ID-lookup callback and `GetActorForKey`). p-tags are resolved through `GetActorForKey` to the real Fediverse actor, which is mentioned and added to `to` so replies, likes and boosts reach people who don't follow us; pubkeys without an AP actor are ignored. `objectURL` only trusts `http(s)` mappings (a note mirrored to Bluesky maps to an `at://` URI, which must not leak into AP). Activities without a Nostr event behind them get a unique ID from `activityID` — the outbox dedups on (inbox, activity ID). `ToZap` enhanced with dual-type `["Zap", "Like"]` for AP server compatibility, bolt11 and amount extension properties. `ToBlock`/`BuildUndoBlock` for cross-protocol mute propagation.
  - `handler.go` — `ap.Handler`: receives incoming AP activities, converts them to Nostr events, publishes to relays. Handles Follow/Unfollow/Delete/Like/Announce. Likes and boosts resolve their target with `resolveNostrID` (our own notes are not in `objects`) and p-tag the target's author. `signEvent` records derived pubkey → actor URL in `actor_keys` (`rememberActorKey`) so the Nostr→AP direction can address that actor later. On Follow, notifies local user via NIP-04 DM to self. `noteToEvent` synchronously pre-fetches `InReplyTo`/`QuoteURL` parent objects before converting (preventing race-condition drops), extracts `<a href>` URLs hidden behind anchor text (skipping mention actor URLs and hashtag search paths), and optionally appends the original post URL when `ShowSourceLink` is set. Thread ancestry walking extended to 10 levels (from 2) for better deep-thread reconstruction. `Note` struct has a `URL` field (human-readable post URL, may differ from AP `id` on some servers). `Announce` (repost) is also pre-fetched synchronously so the Nostr ID lookup succeeds. `ShowSourceLink *atomic.Bool` (updated live by admin settings API). `buildMetadataContent(actor, localDomain)` builds kind-0 JSON including a `nip05` field (`preferredUsername_at_actorHost@localHost`) when `localDomain` is set, so Nostr clients show a verified ✓ badge for bridged actors.
  - `resync.go` — `AccountResyncer`: runs every 24h (and on manual trigger) — iterates all `actor_keys` AP URLs, re-fetches each actor via HTTP, re-publishes kind-0 with fresh profile data including the `nip05` field. Stores `last_resync_at` and `last_resync_count` in the `kv` table. Has a `LocalDomain string` field (wired from `cfg.LocalDomain` in main.go) passed to `buildMetadataContent`.
  - `federation.go` — `Federator`: delivers AP activities outbound. Resolves follower lists, fetches actor inboxes, deduplicates by shared inbox per origin.
  - `client.go` — HTTP client for fetching AP actors/objects with in-memory caching. Defines `ErrGone` for HTTP 410 responses (deleted actors); signature verification skips and accepts activities from gone actors.
  - `crypto.go` / `keys.go` — RSA key management; auto-generates key pair if PEM files don't exist.
  - `types.go` — AP type definitions. `StringOrArray` provides flexible JSON deserialization for `To`/`CC` fields that may be a string or array depending on AP server.
- **`internal/bsky/`** — Bluesky (AT Protocol) bridge (optional):
  - `types.go` — Bluesky XRPC request/response structs (Session, FeedPost, Facet, LikeRecord, RepostRecord, Notification, etc.). Also: `BlobRef`, `Embed`, `EmbedImage`, `SelfLabels` structs for image upload, quote post embeds, and content warning self-labels.
  - `client.go` — Thin XRPC HTTP client. `Authenticate` creates a session via `com.atproto.server.createSession`; re-authenticates automatically on 401. Methods: `CreateRecord`, `DeleteRecord`, `ListNotifications`, `GetProfile`, `GetTimeline`, `MuteActor`, `UnmuteActor`.
  - `transmute.go` — Conversion between Nostr events and Bluesky records. `NostrNoteToFeedPost` truncates to 300 graphemes and builds URL/hashtag facets; `replyParentID` picks the NIP-10 parent (the Poster resolves it to a reply block, since that needs the parent's CID). `NotificationToNostrEvent` maps like/repost → Nostr kinds 7/6 that e-tag the liked Nostr note (looked up from the notification's `reasonSubject`), p-tag its author and carry a `["proxy", atURI, "atproto"]` tag; the Poller signs them with the Bluesky user's derived key. `extractReplyRefs` pulls parent/root AT URIs from a reply record for thread reconstruction. `extractContentFromRecord(record)` extracts post text and appends any link URIs that only appear in rich-text facets (`app.bsky.richtext.facet#link`) or external embed link cards (`app.bsky.embed.external`) but are absent from the plain text. `extractImagesFromRecord(record, authorDID)` returns `[]ImageInfo` for images in `app.bsky.embed.images` embeds; `blobToCDNURL` constructs `cdn.bsky.app` URLs from author DID + blob CID + mimeType. `ExtractImetaTags` parses NIP-94 imeta tags into structured image metadata for blob upload. `BuildSelfLabels` maps NIP-36 content-warning tags to Bluesky self-label values. `buildFacets` accepts an optional DID resolver callback for mention facets (`nostr:npub` → Bluesky DID).
  - `poster.go` — `Poster`: outbound bridge. Handles kind-1 (post), kind-5 (delete), kind-6 (repost), kind-7 "+" (like). Guards against double-bridging via `GetAPIDForObject`. Stores AT URI ↔ Nostr event ID mappings. Every reference to a post (reply root/parent, like/repost subject, quote embed) is a strongRef and needs the CID, fetched with `Client.GetPost`; a bare URI is rejected by Bluesky. The reply root is taken from the Bluesky parent record, not from the Nostr root tag. A reply to one of our own notes whose parent is not on Bluesky yet returns `errParentNotBridged` for up to `selfReplyWait` (2 min) so the outbox retries it instead of posting it detached. Outbound image support via imeta tag extraction and blob upload (max 4 images, 1MB each). Quote post embeds via q-tag → `embed.record` (or `recordWithMedia` when combined with images). Content warning support via NIP-36 → Bluesky self-labels. Mention facets for `nostr:npub` references in post text (best-effort DID resolution). Kind-9735 zap receipts bridged as Bluesky likes.
  - `poller.go` — `Poller`: inbound bridge. Two polling paths: (1) `pollNotifications` — `app.bsky.notification.listNotifications` every 30s; uses `bsky_last_seen_at` kv key to skip already-processed items. Like/repost → Nostr kind-7/6. Reply → threaded Nostr kind-1 signed with a derived key for the Bluesky author's DID (stores AT URI ↔ Nostr event ID); falls back to NIP-04 self-DM if parent not in DB. Mention/quote → NIP-04 self-DM. New follower → NIP-04 self-DM. (2) `pollTimeline` — `app.bsky.feed.getTimeline`; bridges posts from followed accounts as kind-1 events signed with derived keys; uses `bsky_timeline_last_seen_at` kv key. Both paths: call `extractContentFromRecord` (text + hidden link URLs), `extractImagesFromRecord` (image blobs → NIP-94 `imeta` tags + CDN URLs appended to content), and `buildImeta` helper. Optional `ShowSourceLink` field appends `🔗 bsky.app` URL to content. Optional `TriggerCh` triggers immediate poll (used by web admin UI). Inbound content warnings extracted from Bluesky self-labels → NIP-36 `content-warning` tag. Inbound mention facets extracted → Nostr `p`-tags via derived key resolution. All bridged posts include an `r`-tag with the original Bluesky post URL for "View Original" reference.
- **`internal/kvkeys/`** — Names of every key in the `kv` table (settings, cursors, per-account Bluesky keys). Use these constants and builders instead of string literals.
- **`internal/outbox/`** — Persistent delivery queue with at-least-once semantics. `Queue` manages the `outbox` table (enqueue, claim, complete, fail, dead-letter, cleanup). `WorkerPool` runs per-dest-type goroutines that drain the queue. `EnqueueAdapter` implements the enqueuer interfaces for AP/Relay/Bluesky integration.
- **`internal/nostr/`** — Nostr protocol handling:
  - `signer.go` — `Signer`: dual signing — `SignAsUser` uses the real private key; `Sign(event, apID)` derives a deterministic key via `SHA-256(localPrivKey + ":" + apActorID)`. Derived keys cached with `sync.RWMutex`. Also provides `CreateDMToSelf()` (NIP-04 encrypted kind-4 event) for follower notifications.
  - `relay.go` — `RelayPool`: subscribes to a single author's events (kinds 0,1,3,5,6,7,1068,9735,10000,10002,30023) with author filter. Auto-reconnects with 5s backoff. The `created_at` of the newest event seen is persisted in `kv["nostr_last_seen_at"]` (`Cursor`); a restart or reconnect resumes just past it (at most `maxCatchUp` = 24h back) instead of from "now". Events wait for a handler slot rather than being dropped. Supports dynamic relay list changes via `AddRelay`/`RemoveRelay`; sends on a `restartCh` channel to cancel and immediately re-subscribe with the new list (no 5s delay). `Publisher`: publishes events to write relays with per-relay circuit breaker (`relayCircuit`, threshold=3 failures → open for 5 min, half-open auto-retry). Skips open circuits silently after logging "circuit opened" once; logs "relay recovered" on success. **Auto-quarantine:** a relay that fails continuously for longer than `quarantineAfter` (default 1h, tracked via `unreachableSince`, reset by any success) is permanently disabled (`quarantined`) — it is then skipped for *both* publishing and enqueuing (`isDisabled()` gates `EnqueueRelay`) so a dead relay can't grow an unbounded outbox backlog. Quarantine is in-memory (a restart gives the relay a fresh attempt) and cleared by `ResetCircuit()` (the /web "Re-enable" button). `RelayStatus` carries `Quarantined bool` for the admin UI badge. `RelayStatus` type exported for admin UI. `AddRelay`/`RemoveRelay`/`Relays()`/`RelayStatuses()`/`ResetCircuit()` methods.
  - `handler.go` — `Handler`: processes Nostr events. Skips events with `proxy` tag (`IsProxyEvent()`). Optionally mirrors to Bluesky via `BskyPoster` interface. `FollowStore` interface uses `GetAPFollowing` (not `GetFollowing`) so Bluesky `bsky:<did>` entries in the `follows` table do not trigger spurious AP Undo Follow activities when kind-3 is processed. `handleMuteList` for NIP-51 mute list sync: extracts p-tag muted pubkeys, diffs against stored state, propagates adds as AP Block + Bluesky muteActor, removes as Undo(Block) + unmuteActor.
- **`internal/server/`** — Chi-based HTTP server. Endpoints:
  - `/.well-known/webfinger`, `/.well-known/host-meta`, `/.well-known/nodeinfo`, `/.well-known/nostr.json` (NIP-05)
  - `GET/POST /users/{username}` — Actor profile and inbox
  - `GET /users/{username}/followers|following|outbox`
  - `GET /objects/{id}` — AP Note objects
  - `GET /api/healthcheck`
  - Returns 404 for any username that isn't the configured `NostrUsername`.
  - `admin.go` — Web admin UI (mounted at `/web` only when `WEB_ADMIN` is set). HTTP Basic Auth. Dashboard shows bridge-specific stat panels (Nostr/Fediverse/Bluesky/Total), uptime, followers with `@user@domain` formatting, quick links, log with level filters, a **Following** section with per-bridge follow/unfollow management, a **Relays** section (per-relay status with circuit state badge, Test/Reset/Remove buttons, Add input — auto-refreshes every 15s), and a **Settings** section (show-source-link toggle, profile fields, external base URL, zap config — saves to KV and re-publishes kind-0 immediately for profile changes). Endpoints: `GET /web/` (dashboard HTML), `GET /web/api/status` (includes `started_at` unix timestamp), `GET /web/api/stats` (per-bridge counts + `bsky_last_seen`), `GET /web/api/followers`, `POST /web/api/sync-bsky`, `GET /web/api/log` (ring-buffer snapshot as JSON array — fetched on demand, no SSE), `POST /web/api/import-following`, `GET /web/api/following`, `POST /web/api/follow`, `POST /web/api/unfollow`, `GET /web/api/outbox/stats`, `GET /web/api/outbox/dead`, `POST /web/api/outbox/retry`.
  - `settings.go` — `handleGetSettings` / `handleUpdateSettings` for `GET /web/api/settings` and `PATCH /web/api/settings`. PATCH accepts partial JSON (all fields optional pointers); each present field is written to the KV store (key prefix `setting_`) and the live `cfg` struct. `ShowSourceLink` is updated atomically via `s.showSourceLink.Store()`. Profile fields trigger `publishLocalKind0` which signs and publishes a kind-0 event using the current `cfg` values. `Server.showSourceLink *atomic.Bool` is initialized in `New()` and wired from the shared instance in `main.go` via `SetShowSourceLink()`.
  - `relaymgr.go` — `RelayManager` interface + 5 relay management handlers: `GET /web/api/relays` (list with circuit status), `POST /web/api/relays` (add, validates `wss://` prefix), `DELETE /web/api/relays` (remove), `POST /web/api/relays/test` (connect test, returns latency), `POST /web/api/relays/reset-circuit` (reset open circuit). Relay list changes are persisted to `kv["nostr_relays"]` and reloaded at startup to override `NOSTR_RELAY` env var.
  - `followimport.go` — `FollowPublisher` interface + `handleImportFollowing` + shared `mergeAndPublishKind3` helper. `mergeAndPublishKind3(ctx, addPubkeys, removePubkeys)` fetches the existing kind-3 from relays, merges with AP and Bluesky DB follows (via `GetAPFollowing` + `GetBskyFollowing`), applies the add/remove lists, then signs and publishes; returns `(totalFollows, fetchedExisting, error)`. `handleImportFollowing` resolves a batch of Fediverse handles via WebFinger, stores `actor_keys` mappings, and delegates to this helper. `followPublisherAdapter` in `cmd/klistr/main.go` wires `Signer` + `Publisher` to the interface.
  - `followmanage.go` — Three handlers for individual follow management. `BskyClient` interface (satisfied by `*bsky.Client`) provides `FollowActor`, `DeleteRecord`, `GetProfile`, `DID`. **Fediverse follow**: WebFinger → actor URL → derive pubkey → `StoreActorKey` → `mergeAndPublishKind3`; `handleContacts` picks up the event and sends AP Follow automatically. **Fediverse unfollow**: accepts actor URL or `user@domain` → derive pubkey → `mergeAndPublishKind3`; `handleContacts` sends AP Undo Follow. **Bluesky follow**: `GetProfile` → DID → `FollowActor` → store rkey/handle in kv → `StoreActorKey` → `AddFollow(localActorURL, "bsky:"+did)` → `mergeAndPublishKind3`. **Bluesky unfollow**: resolve DID → look up rkey from kv → `DeleteRecord` → `RemoveFollow` → `mergeAndPublishKind3`. `Server.bskyClient` field (set via `SetBskyClient`) holds the interface; nil when Bluesky is not configured.
  - `logbroadcast.go` — `LogBroadcaster`: `io.Writer` that captures every slog line into a 500-line ring buffer. `Lines()` returns a snapshot for the `/web/api/log` endpoint. Wraps `os.Stdout` when `WEB_ADMIN` is set.

### Identity

- **Local AP actor URL**: `https://LOCAL_DOMAIN/users/<NostrUsername>`
- **Nostr event → AP URL**: `https://LOCAL_DOMAIN/objects/<event-id>`
- **AP actor → Nostr keypair**: deterministic derivation via `Signer` (seed = `NostrPrivateKey + ":" + apActorID`)

### Loop Prevention

Three layers:
1. **Relay level**: subscription filtered to local author's pubkey only
2. **Handler level**: `IsProxyEvent()` skips events with `["proxy", ..., "activitypub"]` tag; Bluesky inbound events carry `["proxy", atURI, "atproto"]` tag (also caught by `IsProxyEvent`)
3. **Bluesky outbound**: `GetAPIDForObject(event.ID)` guard — if an AT URI is already stored for a Nostr event ID, the post is skipped

### Database

- SQLite path detection: bare filename → SQLite, `postgres://` prefix → PostgreSQL
- SQLite runs in WAL mode with a pool of 4 connections (one writer at a time); per-connection pragmas (`busy_timeout`, `foreign_keys`, `synchronous`) are set through the DSN so every pooled connection gets them
- Migrations are idempotent (`CREATE TABLE IF NOT EXISTS`, `INSERT OR IGNORE`)
- Follows are stored with full AP actor URLs as both `follower_id` and `followed_id`

### NIP-04 Self-Notifications

Several events trigger a NIP-04 encrypted kind-4 DM to the local user's own pubkey (shared secret derived from the local pubkey/privkey pair — self-addressed):
- New Fediverse follower: `"🔔 New Fediverse follower: @username@domain"`
- New Bluesky follower: `"🔔 New Bluesky follower: @handle.bsky.social"`
- Bluesky mention or quote: `"💬 New Bluesky mention/quote from @handle: ..."`
- Bluesky reply where the parent post is not in the DB (fallback from thread bridging)

## Module

```
module github.com/klppl/klistr
go 1.24.0
```

Key dependencies: `go-chi/chi` (HTTP router), `nbd-wtf/go-nostr` (Nostr protocol, includes NIP-04), `modernc.org/sqlite` (pure-Go SQLite, no CGO), `go-fed/httpsig` (HTTP Signatures for AP), `lib/pq` (PostgreSQL driver).
