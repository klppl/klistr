// Package server implements the HTTP server for the klistr bridge.
// It serves ActivityPub endpoints (actors, objects, inbox, webfinger, etc.)
// and handles all inbound federation from the fediverse.
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"golang.org/x/time/rate"

	"github.com/klppl/klistr/internal/ap"
	"github.com/klppl/klistr/internal/cache"
	"github.com/klppl/klistr/internal/config"
	"github.com/klppl/klistr/internal/db"
	"github.com/klppl/klistr/internal/kvkeys"
)

const (
	activityJSONType = `application/activity+json`
	ldJSONType       = `application/ld+json; profile="https://www.w3.org/ns/activitystreams"`
	version          = "1.0.0"
)

// ActorKeyStore persists derived pubkey ↔ AP actor URL mappings.
type ActorKeyStore interface {
	StoreActorKey(pubkey, apActorURL string) error
	GetActorForKey(pubkey string) (string, bool)
}

// ActorResolver derives a Nostr pubkey for a given AP actor URL.
type ActorResolver interface {
	PublicKey(apActorURL string) (string, error)
}

// OutboxStatsFunc returns aggregate counts from the delivery queue. Provided
// by main.go via SetOutboxStats; nil means the deep healthcheck simply omits
// the outbox section. Avoids server depending on the outbox package directly.
type OutboxStatsFunc func() (pending, claimed, done, dead int, err error)

const (
	// maxConcurrentActivities is the total inbox concurrency cap.
	// Activities arriving beyond this limit receive a 503 response.
	maxConcurrentActivities = 50

	// maxPerOriginConcurrency is the per-origin (AP actor hostname) concurrency cap.
	// Prevents a single noisy origin from consuming the entire global semaphore.
	maxPerOriginConcurrency = 5

	// inboxRateLimit is the steady-state inbox request rate allowed per remote IP.
	// 5 req/s is generous for any legitimate AP server; a flood attacker burns
	// through the burst allowance and then hits this ceiling.
	inboxRateLimit = rate.Limit(5)

	// inboxRateBurst is the token-bucket burst capacity per remote IP.
	// Allows a short burst (e.g. Mastodon delivering a backlog) without 429s.
	inboxRateBurst = 20

	// nip05RateLimit is the per-IP rate budget for /.well-known/nostr.json.
	// Higher than inbox because Nostr clients commonly do many parallel NIP-05
	// lookups when rendering a feed (one per author). 30/s sustained + burst 60
	// is comfortable for legit clients but stops the outbound-WebFinger
	// amplification attack flat.
	nip05RateLimit = rate.Limit(30)
	nip05RateBurst = 60

	// ipLimiterTTL is how long an idle IP's token bucket is retained before eviction.
	ipLimiterTTL = 5 * time.Minute

	// nip05CacheSize bounds the in-memory remote-handle→pubkey cache. ~5000
	// entries is plenty for a single-user bridge (each entry is one resolved
	// handle a Nostr client has ever asked us about).
	nip05CacheSize = 5_000
)

// ipRateLimiter maintains a per-remote-IP token bucket to bound the request
// rate from each source before any expensive work is done. Reused by the
// inbox (signature-verification gate) and /.well-known/nostr.json
// (outbound-WebFinger amplification gate) with different rate budgets.
type ipRateLimiter struct {
	mu      sync.Mutex
	entries map[string]*ipEntry
	rate    rate.Limit
	burst   int
}

type ipEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

func newIPRateLimiter(r rate.Limit, burst int) *ipRateLimiter {
	l := &ipRateLimiter{
		entries: make(map[string]*ipEntry),
		rate:    r,
		burst:   burst,
	}
	// Background goroutine evicts stale entries so the map doesn't grow
	// unboundedly over long uptimes with many distinct source IPs.
	go func() {
		ticker := time.NewTicker(ipLimiterTTL)
		defer ticker.Stop()
		for range ticker.C {
			l.evictStale()
		}
	}()
	return l
}

// allow returns true and consumes a token if the remote IP is within its rate
// limit. Returns false immediately (no blocking) when the bucket is empty.
func (l *ipRateLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[ip]
	if !ok {
		e = &ipEntry{limiter: rate.NewLimiter(l.rate, l.burst)}
		l.entries[ip] = e
	}
	e.lastSeen = time.Now()
	return e.limiter.Allow()
}

func (l *ipRateLimiter) evictStale() {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := time.Now().Add(-ipLimiterTTL)
	for ip, e := range l.entries {
		if e.lastSeen.Before(cutoff) {
			delete(l.entries, ip)
		}
	}
}

// inboxLimiter is a per-origin concurrent-activity counter.
// It tracks how many inbox activities from each origin hostname are currently
// in flight and rejects new ones once the per-origin cap is reached.
type inboxLimiter struct {
	mu     sync.Mutex
	counts map[string]int
}

func newInboxLimiter() *inboxLimiter {
	return &inboxLimiter{counts: make(map[string]int)}
}

// acquire increments the counter for origin and returns true.
// Returns false (without incrementing) when the per-origin cap is exceeded.
func (l *inboxLimiter) acquire(origin string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.counts[origin] >= maxPerOriginConcurrency {
		return false
	}
	l.counts[origin]++
	return true
}

// release decrements the counter for origin and removes the entry when it
// reaches zero so the map does not grow unboundedly.
func (l *inboxLimiter) release(origin string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.counts[origin] > 0 {
		l.counts[origin]--
	}
	if l.counts[origin] == 0 {
		delete(l.counts, origin)
	}
}

// Server is the main HTTP server for klistr.
type Server struct {
	cfg            *config.Config
	store          *db.Store
	keyPair        *ap.KeyPair
	apHandler      *ap.APHandler
	router         *chi.Mux
	actorKeyStore  ActorKeyStore
	actorResolver  ActorResolver
	startedAt      time.Time
	inboxSem       chan struct{}  // global concurrency cap for inbox processing
	inboxLimiter   *inboxLimiter  // per-origin concurrency cap
	inboxIPLimiter *ipRateLimiter // per-remote-IP token-bucket rate limiter (inbox)
	nip05IPLimiter *ipRateLimiter // per-remote-IP token-bucket rate limiter (NIP-05)

	// Optional — set before Start() is called.
	logBroadcaster    *LogBroadcaster
	bskyTrigger       chan struct{}
	resyncTrigger     chan struct{}
	followPublisher   FollowPublisher
	bskyClient        BskyClient
	relayManager      RelayManager
	outboxStats       OutboxStatsFunc
	showSourceLink    *atomic.Bool
	autoAcceptFollows *atomic.Bool

	// nip05Cache caches NIP-05 remote handle lookups (lowercase name → pubkey).
	// Eliminates repeated WebFinger calls for the same handle across concurrent
	// requests. NIP-05 names are case-insensitive so the key is lowercased.
	// Bounded LRU to cap memory under sustained unique-name traffic.
	nip05Cache *cache.LRU[string, string]

	// csrfToken is a random 32-hex-character token generated at startup.
	// The admin UI reads it from GET /web/api/status and sends it back in the
	// X-CSRF-Token header on all mutating requests. csrfMiddleware validates it.
	csrfToken string
}

// New creates a new Server.
func New(cfg *config.Config, store *db.Store, keyPair *ap.KeyPair, apHandler *ap.APHandler, actorKeyStore ActorKeyStore, actorResolver ActorResolver) *Server {
	tokenBytes := make([]byte, 16)
	if _, err := rand.Read(tokenBytes); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	s := &Server{
		cfg:               cfg,
		store:             store,
		keyPair:           keyPair,
		apHandler:         apHandler,
		actorKeyStore:     actorKeyStore,
		actorResolver:     actorResolver,
		startedAt:         time.Now(),
		inboxSem:          make(chan struct{}, maxConcurrentActivities),
		inboxLimiter:      newInboxLimiter(),
		inboxIPLimiter:    newIPRateLimiter(inboxRateLimit, inboxRateBurst),
		nip05IPLimiter:    newIPRateLimiter(nip05RateLimit, nip05RateBurst),
		nip05Cache:        cache.New[string, string](nip05CacheSize),
		showSourceLink:    &atomic.Bool{},
		autoAcceptFollows: func() *atomic.Bool { b := &atomic.Bool{}; b.Store(true); return b }(),
		csrfToken:         hex.EncodeToString(tokenBytes),
	}
	s.router = s.buildRouter()
	return s
}

// SetLogBroadcaster attaches a LogBroadcaster for the /web/log/stream SSE endpoint.
func (s *Server) SetLogBroadcaster(lb *LogBroadcaster) { s.logBroadcaster = lb }

// SetBskyTrigger attaches a channel that, when sent to, triggers an immediate
// Bluesky poll. Nil disables the Force Sync button.
func (s *Server) SetBskyTrigger(ch chan struct{}) { s.bskyTrigger = ch }

// SetFollowPublisher attaches the follow publisher used by the import endpoint.
func (s *Server) SetFollowPublisher(fp FollowPublisher) { s.followPublisher = fp }

// SetResyncTrigger attaches a channel that, when sent to, triggers an immediate
// account profile resync. Nil disables the Re-sync Accounts button.
func (s *Server) SetResyncTrigger(ch chan struct{}) { s.resyncTrigger = ch }

// SetBskyClient attaches the Bluesky client used for individual follow management.
// Nil disables the Bluesky follow/unfollow endpoints.
func (s *Server) SetBskyClient(c BskyClient) { s.bskyClient = c }

// SetRelayManager attaches the relay manager for the /web relay management endpoints.
func (s *Server) SetRelayManager(rm RelayManager) { s.relayManager = rm }

// SetOutboxStats attaches an outbox stats function for the deep healthcheck.
// When nil, the healthcheck omits outbox status.
func (s *Server) SetOutboxStats(fn OutboxStatsFunc) { s.outboxStats = fn }

// SetShowSourceLink attaches the shared atomic bool controlling whether bridged
// notes include a source link. Updated live by the admin settings API.
func (s *Server) SetShowSourceLink(b *atomic.Bool) { s.showSourceLink = b }

// SetAutoAcceptFollows attaches the shared atomic bool controlling whether
// incoming AP follows are auto-accepted. Updated live by the admin settings API.
func (s *Server) SetAutoAcceptFollows(b *atomic.Bool) { s.autoAcceptFollows = b }

// Start runs the HTTP server until ctx is cancelled.
func (s *Server) Start(ctx context.Context) {
	addr := ":" + s.cfg.Port
	srv := &http.Server{
		Addr:         addr,
		Handler:      s.router,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	slog.Info("starting HTTP server", "addr", addr, "domain", s.cfg.LocalDomain)

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutCtx); err != nil {
			slog.Error("server shutdown error", "error", err)
		}
	}()

	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("server error", "error", err)
	}
}

func (s *Server) buildRouter() *chi.Mux {
	r := chi.NewRouter()

	r.Use(middleware.RealIP)
	r.Use(loggingMiddleware)
	r.Use(middleware.Recoverer)
	r.Use(corsMiddleware)

	// Health check. Always returns HTTP 200; `ok` in the JSON body is the
	// real signal so load balancers / monitors don't pretzel around partial
	// degradation. See handleHealthcheck for the per-subsystem details.
	r.Get("/api/healthcheck", s.handleHealthcheck)

	// Discovery endpoints.
	r.Get("/.well-known/webfinger", s.handleWebFinger)
	r.Get("/.well-known/host-meta", s.handleHostMeta)
	r.Get("/.well-known/nodeinfo", s.handleNodeInfo)
	r.Get("/.well-known/nostr.json", s.handleNIP05)

	// NodeInfo schema.
	r.Get("/nodeinfo/{version}", s.handleNodeInfoSchema)

	// ActivityPub actor endpoints.
	r.Get("/users/{username}", s.handleActor)
	r.Get("/users/{username}/followers", s.handleFollowers)
	r.Get("/users/{username}/following", s.handleFollowing)
	r.Get("/users/{username}/outbox", s.handleOutbox)
	r.Post("/users/{username}/inbox", s.handleInbox)

	// ActivityPub object endpoints.
	r.Get("/objects/{id}", s.handleObject)

	// Shared inbox.
	r.Post("/inbox", s.handleInbox)

	// Service actor.
	r.Get("/actor", s.handleServiceActor)

	r.Get("/tags/{tag}", s.handleTag)

	// Root — basic info page.
	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintf(w, "klistr - a self-hosted personal bridge that connects your Nostr identity to the Fediverse and Bluesky.\nhttps://github.com/klppl/klistr\n\nRunning on %s\n", s.cfg.LocalDomain)
	})

	// Web admin UI — only mounted when WEB_ADMIN password is configured.
	if s.cfg.WebAdminPassword != "" {
		r.Route("/web", func(r chi.Router) {
			r.Use(s.adminAuth)
			r.Use(s.csrfMiddleware)
			r.Get("/", s.handleAdminDashboard)
			r.Get("/api/log", s.handleAdminLogSnapshot)
			r.Get("/api/status", s.handleAdminStatus)
			r.Get("/api/stats", s.handleAdminStats)
			r.Get("/api/followers", s.handleAdminFollowers)
			r.Post("/api/sync-bsky", s.handleAdminSyncBsky)
			r.Post("/api/resync-accounts", s.handleAdminResyncAccounts)
			r.Post("/api/import-following", s.handleImportFollowing)
			r.Post("/api/import-bsky-following", s.handleImportBskyFollowing)
			r.Get("/api/following", s.handleGetFollowing)
			r.Post("/api/follow", s.handleAddFollow)
			r.Post("/api/unfollow", s.handleRemoveFollow)
			r.Post("/api/resync-follows", s.handleResyncFollowProfiles)
			r.Get("/api/relays", s.handleGetRelays)
			r.Post("/api/relays", s.handleAddRelay)
			r.Delete("/api/relays", s.handleRemoveRelay)
			r.Post("/api/relays/test", s.handleTestRelay)
			r.Post("/api/relays/reset-circuit", s.handleResetRelayCircuit)
			r.Get("/api/settings", s.handleGetSettings)
			r.Patch("/api/settings", s.handleUpdateSettings)
			r.Post("/api/republish-kind0", s.handleRepublishKind0)
			r.Post("/api/republish-kind3", s.handleRepublishKind3)
			r.Post("/api/refollow-all", s.handleRefollowAll)
			r.Post("/api/wipe-follows", s.handleWipeFollows)
			r.Get("/api/audit-log", s.handleGetAuditLog)
		})
	}

	return r
}

// ─── ActivityPub Handlers ─────────────────────────────────────────────────────

func (s *Server) handleActor(w http.ResponseWriter, r *http.Request) {
	username := chi.URLParam(r, "username")
	if username != s.cfg.NostrUsername {
		http.NotFound(w, r)
		return
	}

	actorURL := s.cfg.BaseURL("/users/" + username)
	actor := &ap.Actor{
		ID:                actorURL,
		Type:              "Person",
		PreferredUsername: username,
		Name:              s.cfg.NostrDisplayName,
		Summary:           s.cfg.NostrSummary,
		Inbox:             actorURL + "/inbox",
		Outbox:            actorURL + "/outbox",
		Followers:         actorURL + "/followers",
		Following:         actorURL + "/following",
		PublicKey: &ap.PublicKey{
			ID:           actorURL + "#main-key",
			Owner:        actorURL,
			PublicKeyPem: s.keyPair.PublicPEM,
		},
		Endpoints: &ap.Endpoints{
			SharedInbox: s.cfg.BaseURL("/inbox"),
		},
		ProxyOf: []ap.Proxy{{
			Protocol:      ap.NostrProtocolURI,
			Proxied:       s.cfg.NostrNpub,
			Authoritative: true,
		}},
	}
	if s.cfg.NostrPicture != "" {
		actor.Icon = &ap.Image{Type: "Image", URL: s.cfg.NostrPicture}
	}
	if s.cfg.NostrBanner != "" {
		actor.Image = &ap.Image{Type: "Image", URL: s.cfg.NostrBanner}
	}

	// Profile metadata can change via the settings UI; keep the window short
	// enough that bridged servers see an updated avatar/bio within a few min.
	w.Header().Set("Cache-Control", "public, max-age=300")
	apResponse(w, ap.WithContext(actor))
}

func (s *Server) handleObject(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}

	// Return a minimal note — in a full implementation we'd fetch from relay.
	note := map[string]interface{}{
		"@context":     ap.DefaultContext,
		"id":           s.cfg.BaseURL("/objects/" + id),
		"type":         "Note",
		"attributedTo": s.localActorURL(),
		"content":      "",
	}
	// Note objects are immutable once created (edits go through Update activities
	// which fan out to follower inboxes anyway). Aggressive caching here cuts
	// down on re-fetches by AP servers indexing thread context or rendering links.
	w.Header().Set("Cache-Control", "public, max-age=3600")
	apResponse(w, note)
}

func (s *Server) handleFollowers(w http.ResponseWriter, r *http.Request) {
	username := chi.URLParam(r, "username")
	if username != s.cfg.NostrUsername {
		http.NotFound(w, r)
		return
	}

	// Only AP followers (http URLs) belong in the ActivityPub followers collection.
	localActorURL := s.localActorURL()
	followers, err := s.store.GetAPFollowers(localActorURL)
	if err != nil {
		slog.Error("get followers", "error", err)
		followers = []string{}
	}

	collection := ap.OrderedCollection{
		Context:      ap.DefaultContext,
		ID:           localActorURL + "/followers",
		Type:         "OrderedCollection",
		TotalItems:   len(followers),
		OrderedItems: followers,
	}
	apResponse(w, collection)
}

func (s *Server) handleFollowing(w http.ResponseWriter, r *http.Request) {
	username := chi.URLParam(r, "username")
	if username != s.cfg.NostrUsername {
		http.NotFound(w, r)
		return
	}

	localActorURL := s.localActorURL()
	following, err := s.store.GetFollowing(localActorURL)
	if err != nil {
		following = []string{}
	}

	collection := ap.OrderedCollection{
		Context:      ap.DefaultContext,
		ID:           localActorURL + "/following",
		Type:         "OrderedCollection",
		TotalItems:   len(following),
		OrderedItems: following,
	}
	apResponse(w, collection)
}

const outboxPageSize = 20

func (s *Server) handleOutbox(w http.ResponseWriter, r *http.Request) {
	username := chi.URLParam(r, "username")
	if username != s.cfg.NostrUsername {
		http.NotFound(w, r)
		return
	}

	localActorURL := s.localActorURL()
	outboxURL := localActorURL + "/outbox"

	// Local objects have ap_id starting with our objects URL prefix.
	objectPrefix := s.cfg.BaseURL("/objects/")

	if r.URL.Query().Get("page") == "true" {
		// Return a page of Create activities wrapping local object URLs.
		ids, err := s.store.GetRecentLocalObjects(objectPrefix, outboxPageSize)
		if err != nil {
			slog.Warn("outbox: failed to fetch local objects", "error", err)
			ids = nil
		}

		items := make([]interface{}, 0, len(ids))
		for _, apID := range ids {
			items = append(items, map[string]interface{}{
				"type":   "Create",
				"id":     apID + "#create",
				"actor":  localActorURL,
				"object": apID,
				"to":     []string{ap.PublicURI},
			})
		}

		page := map[string]interface{}{
			"@context":     ap.DefaultContext,
			"id":           outboxURL + "?page=true",
			"type":         "OrderedCollectionPage",
			"partOf":       outboxURL,
			"orderedItems": items,
		}
		apResponse(w, page)
		return
	}

	// Root collection: report count and link to first page.
	count, err := s.store.GetLocalObjectCount(objectPrefix)
	if err != nil {
		slog.Warn("outbox: failed to count local objects", "error", err)
		count = 0
	}

	collection := map[string]interface{}{
		"@context":   ap.DefaultContext,
		"id":         outboxURL,
		"type":       "OrderedCollection",
		"totalItems": count,
		"first":      outboxURL + "?page=true",
	}
	apResponse(w, collection)
}

func (s *Server) handleTag(w http.ResponseWriter, r *http.Request) {
	tag := chi.URLParam(r, "tag")
	collection := ap.OrderedCollection{
		Context:      ap.DefaultContext,
		ID:           s.cfg.BaseURL("/tags/" + tag),
		Type:         "OrderedCollection",
		TotalItems:   0,
		OrderedItems: []interface{}{},
	}
	apResponse(w, collection)
}

func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request) {
	// Rate-limit by remote IP before doing any expensive work. Signature
	// verification requires an outbound HTTP call to fetch the actor's public
	// key; allowing unlimited requests would let an attacker exhaust the actor
	// cache and saturate outbound connections with zero cost on their side.
	remoteIP, _, _ := net.SplitHostPort(r.RemoteAddr)
	if remoteIP == "" {
		remoteIP = r.RemoteAddr
	}
	if !s.inboxIPLimiter.allow(remoteIP) {
		slog.Warn("inbox IP rate limit exceeded", "remote", r.RemoteAddr)
		w.Header().Set("Retry-After", "1")
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}

	// Read the body first so we can verify the Digest header before (and
	// independently of) the HTTP signature check.
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20)) // 1MB limit
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}

	// Verify HTTP signature and Digest header.
	// actorGone is set when the signing actor returned HTTP 410. We defer the
	// accept/reject decision until after we know the activity type: only
	// "Delete" activities may be accepted without a verifiable signature.
	var actorGone bool
	var signingActorURL string
	if s.cfg.SignFetch {
		// Verify Digest header: confirms body was not modified in transit after signing.
		if err := ap.VerifyDigest(body, r.Header.Get("Digest")); err != nil {
			slog.Warn("inbox digest mismatch", "error", err, "remote", r.RemoteAddr)
			http.Error(w, "digest mismatch", http.StatusUnauthorized)
			return
		}
		keyID, err := ap.VerifySignature(r)
		if err != nil {
			if errors.Is(err, ap.ErrActorGone) {
				actorGone = true
			} else {
				slog.Warn("invalid HTTP signature", "error", err, "remote", r.RemoteAddr)
				http.Error(w, "invalid signature", http.StatusUnauthorized)
				return
			}
		}
		// Strip the key fragment (`#main-key`, `#publicKey`, etc.) to get the
		// signing actor's URL. Some servers use the actor URL as the keyID
		// directly with no fragment — that case naturally yields the URL.
		if i := strings.IndexByte(keyID, '#'); i >= 0 {
			signingActorURL = keyID[:i]
		} else {
			signingActorURL = keyID
		}
	}

	// Now that we have the body, enforce two body-dependent checks:
	//   1. Gone-actor restriction: only Delete activities may proceed without a
	//      verifiable signature.
	//   2. Actor-match: the body's `actor` field must equal the signing key's
	//      owner. Without this check, any valid signer could spoof any actor by
	//      lying in the body — the signature verifies (the bytes really came
	//      from them) but the activity is processed as the impersonated actor.
	var peek struct {
		Type  string          `json:"type"`
		Actor json.RawMessage `json:"actor"`
	}
	_ = json.Unmarshal(body, &peek)

	if actorGone {
		if peek.Type != "Delete" {
			slog.Warn("rejecting non-Delete activity from gone actor",
				"type", peek.Type, "remote", r.RemoteAddr)
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}
		slog.Debug("accepting Delete from gone actor", "remote", r.RemoteAddr)
	} else if s.cfg.SignFetch {
		bodyActor := parseActorURL(peek.Actor)
		if bodyActor == "" {
			slog.Warn("inbox missing or unparseable actor field", "remote", r.RemoteAddr)
			http.Error(w, "missing actor", http.StatusBadRequest)
			return
		}
		if !actorURLsEqual(bodyActor, signingActorURL) {
			slog.Warn("inbox actor-mismatch (signing key owner != body actor)",
				"signing_actor", signingActorURL,
				"body_actor", bodyActor,
				"remote", r.RemoteAddr)
			http.Error(w, "actor mismatch", http.StatusUnauthorized)
			return
		}
	}

	// Derive the origin hostname for per-actor rate limiting.
	// Prefer the actor URL from the body; fall back to the remote IP.
	origin := actorOrigin(body, r.RemoteAddr)

	// Per-origin concurrency check (before the global semaphore).
	if !s.inboxLimiter.acquire(origin) {
		slog.Warn("per-origin inbox rate limit exceeded", "origin", origin)
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}

	// Global concurrency check.
	select {
	case s.inboxSem <- struct{}{}:
	default:
		s.inboxLimiter.release(origin)
		slog.Warn("inbox overloaded, dropping activity", "remote", r.RemoteAddr)
		http.Error(w, "too many requests", http.StatusServiceUnavailable)
		return
	}

	go func() {
		defer s.inboxLimiter.release(origin)
		defer func() { <-s.inboxSem }()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.apHandler.HandleActivity(ctx, json.RawMessage(body)); err != nil {
			slog.Warn("failed to handle activity", "error", err)
		}
	}()

	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) handleServiceActor(w http.ResponseWriter, r *http.Request) {
	actor := &ap.Actor{
		ID:                s.cfg.BaseURL("/actor"),
		Type:              "Application",
		Name:              "klistr",
		PreferredUsername: "klistr",
		Inbox:             s.cfg.BaseURL("/inbox"),
		Outbox:            s.cfg.BaseURL("/actor/outbox"),
		PublicKey: &ap.PublicKey{
			ID:           s.cfg.BaseURL("/actor#main-key"),
			Owner:        s.cfg.BaseURL("/actor"),
			PublicKeyPem: s.keyPair.PublicPEM,
		},
		URL: "https://github.com/klppl/klistr",
	}
	apResponse(w, ap.WithContext(actor))
}

// ─── Discovery Handlers ───────────────────────────────────────────────────────

func (s *Server) handleWebFinger(w http.ResponseWriter, r *http.Request) {
	resource := r.URL.Query().Get("resource")
	if resource == "" {
		http.Error(w, "missing resource", http.StatusBadRequest)
		return
	}

	// Parse acct: URIs like acct:alice@example.com
	acct := strings.TrimPrefix(resource, "acct:")
	parts := strings.SplitN(acct, "@", 2)
	if len(parts) != 2 {
		http.Error(w, "invalid resource", http.StatusBadRequest)
		return
	}

	user := parts[0]
	host := parts[1]
	localHost := s.cfg.URL().Host

	// DNS host comparison is case-insensitive (RFC 4343); usernames in the
	// Fediverse are also normalised case-insensitively by Mastodon/Pleroma.
	// Case-sensitive comparison here would 404 valid lookups with mixed case.
	if !strings.EqualFold(host, localHost) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	if !strings.EqualFold(user, s.cfg.NostrUsername) {
		http.NotFound(w, r)
		return
	}

	actorURL := s.localActorURL()

	resp := ap.WebFingerResponse{
		Subject: resource,
		Aliases: []string{actorURL},
		Links: []ap.WebFingerLink{
			{
				Rel:  "self",
				Type: activityJSONType,
				Href: actorURL,
			},
			{
				Rel:      "http://ostatus.org/schema/1.0/subscribe",
				Template: s.cfg.BaseURL("/authorize_interaction?uri={uri}"),
			},
		},
	}

	w.Header().Set("Content-Type", "application/jrd+json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	cacheHeaders(w, 3600)
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleNIP05(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if name == "" {
		jsonResponse(w, map[string]interface{}{"names": map[string]string{}}, http.StatusOK)
		return
	}

	// Rate-limit per remote IP. resolveRemoteHandle below makes outbound
	// WebFinger calls on a cache miss — without this gate an attacker could
	// amplify each inbound request into outbound HTTPS to an arbitrary domain.
	// Limiter is nil when Server is built via direct struct literal (tests);
	// in that path we skip the check.
	if s.nip05IPLimiter != nil {
		remoteIP, _, _ := net.SplitHostPort(r.RemoteAddr)
		if remoteIP == "" {
			remoteIP = r.RemoteAddr
		}
		if !s.nip05IPLimiter.allow(remoteIP) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
	}

	// Local user. NIP-05 names are case-insensitive per spec; echo back the
	// requested name verbatim so the client can map its query to its display.
	if strings.EqualFold(name, s.cfg.NostrUsername) {
		jsonResponse(w, map[string]interface{}{
			"names": map[string]string{name: s.cfg.NostrPublicKey},
		}, http.StatusOK)
		return
	}

	// Fediverse handle lookup: "alice_at_mastodon.social" → "alice@mastodon.social"
	if s.actorKeyStore != nil && s.actorResolver != nil {
		if pubkey, ok := s.resolveRemoteHandle(r.Context(), name); ok {
			jsonResponse(w, map[string]interface{}{
				"names": map[string]string{name: pubkey},
			}, http.StatusOK)
			return
		}
	}

	// Bluesky handle lookup: "alice.bsky.social" → stored DID → derived pubkey.
	if s.actorResolver != nil {
		if pubkey, ok := s.resolveBskyHandle(name); ok {
			jsonResponse(w, map[string]interface{}{
				"names": map[string]string{name: pubkey},
			}, http.StatusOK)
			return
		}
	}

	jsonResponse(w, map[string]interface{}{"names": map[string]string{}}, http.StatusOK)
}

// resolveBskyHandle looks up the DID stored for a Bluesky handle (written by
// the Poller when it first bridges the author's profile) and returns the
// derived Nostr pubkey.
func (s *Server) resolveBskyHandle(handle string) (string, bool) {
	did, ok := s.store.GetKV(kvkeys.BskyDID(handle))
	if !ok || did == "" {
		return "", false
	}
	pubkey, err := s.actorResolver.PublicKey(did)
	if err != nil {
		slog.Warn("NIP-05: failed to derive pubkey for bsky handle", "handle", handle, "error", err)
		return "", false
	}
	slog.Info("NIP-05: resolved bsky handle", "handle", handle, "pubkey", pubkey[:8])
	return pubkey, true
}

// resolveRemoteHandle converts a name like "alice_at_mastodon.social" into a
// Fediverse handle, resolves it via WebFinger, and returns the derived Nostr pubkey.
// Results are cached in memory (keyed on lowercase name) so repeated NIP-05
// lookups for the same handle — including case variants — skip the network call.
func (s *Server) resolveRemoteHandle(ctx context.Context, name string) (string, bool) {
	handle := remoteHandleToFediverse(name)
	if handle == "" {
		return "", false
	}

	// NIP-05 names are case-insensitive; normalise before cache lookup so that
	// "FruH_at_mastodonsweden.se" and "fruh_at_mastodonsweden.se" share one entry.
	cacheKey := strings.ToLower(name)
	if pubkey, ok := s.nip05Cache.Get(cacheKey); ok {
		return pubkey, true
	}

	actorURL, err := ap.WebFingerResolve(ctx, handle)
	if err != nil {
		slog.Debug("NIP-05: WebFinger failed", "handle", handle, "error", err)
		return "", false
	}

	pubkey, err := s.actorResolver.PublicKey(actorURL)
	if err != nil {
		slog.Warn("NIP-05: failed to derive pubkey", "actor", actorURL, "error", err)
		return "", false
	}

	if err := s.actorKeyStore.StoreActorKey(pubkey, actorURL); err != nil {
		slog.Warn("NIP-05: failed to store actor key", "error", err)
	}

	s.nip05Cache.Add(cacheKey, pubkey)
	slog.Info("NIP-05: resolved remote handle", "name", name, "handle", handle, "actor", actorURL, "pubkey", pubkey[:8])
	return pubkey, true
}

// remoteHandleToFediverse converts "alice_at_mastodon.social" → "alice@mastodon.social".
// Returns "" if the name doesn't match the expected pattern.
func remoteHandleToFediverse(name string) string {
	const sep = "_at_"
	idx := strings.Index(name, sep)
	if idx <= 0 {
		return ""
	}
	user := name[:idx]
	domain := name[idx+len(sep):]
	if user == "" || domain == "" || !strings.Contains(domain, ".") {
		return ""
	}
	return user + "@" + domain
}

func (s *Server) handleHostMeta(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/xrd+xml")
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<XRD xmlns="http://docs.oasis-open.org/ns/xri/xrd-1.0">
  <Link rel="lrdd" template="%s/.well-known/webfinger?resource={uri}"/>
</XRD>`, s.cfg.LocalDomain)
}

func (s *Server) handleNodeInfo(w http.ResponseWriter, r *http.Request) {
	resp := map[string]interface{}{
		"links": []map[string]string{
			{
				"rel":  "http://nodeinfo.diaspora.software/ns/schema/2.1",
				"href": s.cfg.BaseURL("/nodeinfo/2.1"),
			},
		},
	}
	cacheHeaders(w, 3600)
	jsonResponse(w, resp, http.StatusOK)
}

func (s *Server) handleNodeInfoSchema(w http.ResponseWriter, r *http.Request) {
	v := chi.URLParam(r, "version")
	if v != "2.0" && v != "2.1" {
		http.Error(w, "unsupported nodeinfo version", http.StatusNotFound)
		return
	}

	info := ap.NodeInfo{
		Version: "2.1",
		Software: ap.NodeInfoSoftware{
			Name:    "klistr",
			Version: version,
		},
		Protocols: []string{"activitypub"},
		Usage: ap.NodeInfoUsage{
			Users: ap.NodeInfoUsers{},
		},
		OpenRegistrations: false,
	}
	cacheHeaders(w, 3600)
	jsonResponse(w, info, http.StatusOK)
}

// actorOrigin extracts the hostname of the AP actor from the raw activity body.
// Falls back to the remote IP address if the actor field is absent or unparseable.
// Used as the key for per-origin inbox rate limiting.
func actorOrigin(body []byte, remoteAddr string) string {
	var a struct {
		Actor string `json:"actor"`
	}
	if json.Unmarshal(body, &a) == nil && a.Actor != "" {
		if u, err := url.Parse(a.Actor); err == nil && u.Host != "" {
			return u.Host
		}
	}
	// Fallback: use the connecting IP (strip port if present).
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

// parseActorURL extracts an actor URL from the "actor" field of an inbound
// activity. The field may be a string (Mastodon, Pleroma) or an embedded object
// with an "id" field (older or non-conforming servers). Empty string on miss.
func parseActorURL(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	// Try the common case first: a JSON string.
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	// Fall back to an object with an "id" field.
	var obj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return strings.TrimSpace(obj.ID)
	}
	return ""
}

// actorURLsEqual compares two actor URLs for equality under the canonicalization
// AP servers actually disagree on: scheme + host are case-insensitive (per RFC
// 3986); path is case-sensitive; a single trailing slash is ignored. Anything
// stricter risks false negatives that would block legitimate Mastodon /
// Pleroma / Misskey deliveries.
func actorURLsEqual(a, b string) bool {
	canon := func(u string) string {
		u = strings.TrimRight(u, "/")
		parsed, err := url.Parse(u)
		if err != nil {
			return strings.ToLower(u) // best-effort fallback
		}
		parsed.Scheme = strings.ToLower(parsed.Scheme)
		parsed.Host = strings.ToLower(parsed.Host)
		return parsed.String()
	}
	return canon(a) == canon(b)
}

// ─── Audit log ────────────────────────────────────────────────────────────────

// auditLog records an admin mutation in the persistent audit log.
// Failures are logged at Warn level but never propagated — audit logging is
// best-effort and must never block or fail a user-visible operation.
func (s *Server) auditLog(action, detail string) {
	if err := s.store.WriteAuditLog(action, detail); err != nil {
		slog.Warn("audit log write failed", "action", action, "error", err)
	}
}

// handleGetAuditLog returns the 200 most recent admin audit log entries.
//
// GET /web/api/audit-log
func (s *Server) handleGetAuditLog(w http.ResponseWriter, r *http.Request) {
	entries, err := s.store.GetAuditLog(200)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read audit log")
		return
	}
	if entries == nil {
		entries = []db.AuditLogEntry{}
	}
	jsonResponse(w, entries, http.StatusOK)
}

// ─── Utility functions ────────────────────────────────────────────────────────

func apResponse(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", activityJSONType)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("failed to encode AP response", "error", err)
	}
}

func jsonResponse(w http.ResponseWriter, v interface{}, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("failed to encode JSON response", "error", err)
	}
}

// writeError sends the error shape every /web/api handler uses: {"error": msg}.
func writeError(w http.ResponseWriter, status int, msg string) {
	jsonResponse(w, map[string]string{"error": msg}, status)
}

// decodeJSON decodes the request body into v. On failure it writes a 400 and
// returns false, so handlers can simply return.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	return true
}

// localActorURL returns the AP actor URL of the bridged local user.
func (s *Server) localActorURL() string {
	return s.cfg.BaseURL("/users/" + s.cfg.NostrUsername)
}

func cacheHeaders(w http.ResponseWriter, maxAge int) {
	w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", maxAge))
}

// loggingMiddleware logs each HTTP request.
func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		wrapped := &responseWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(wrapped, r)
		slog.Debug("http request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", wrapped.status,
			"duration", time.Since(start),
			"remote", r.RemoteAddr,
		)
	})
}

// corsMiddleware adds CORS headers for fediverse compatibility.
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type responseWriter struct {
	http.ResponseWriter
	status int
}

func (rw *responseWriter) WriteHeader(status int) {
	rw.status = status
	rw.ResponseWriter.WriteHeader(status)
}

// Unwrap allows http.ResponseController to reach the underlying ResponseWriter
// so SetWriteDeadline works correctly (e.g. for long-lived SSE connections).
func (rw *responseWriter) Unwrap() http.ResponseWriter {
	return rw.ResponseWriter
}
