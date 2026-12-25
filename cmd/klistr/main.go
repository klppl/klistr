// klistr is a self-hosted personal bridge that connects your Nostr identity to the Fediverse.
// It runs as a single binary with SQLite by default, requiring no external
// database for self-hosted deployments.
//
// Usage:
//
//	export NOSTR_PRIVATE_KEY=<your hex private key>
//	export NOSTR_USERNAME=alice
//	export LOCAL_DOMAIN=https://yourdomain.com
//	export NOSTR_RELAY=wss://relay.mostr.pub,wss://relay.damus.io
//	./klistr
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"encoding/json"

	"github.com/klppl/klistr/internal/ap"
	"github.com/klppl/klistr/internal/bsky"
	"github.com/klppl/klistr/internal/config"
	"github.com/klppl/klistr/internal/db"
	nostrpkg "github.com/klppl/klistr/internal/nostr"
	"github.com/klppl/klistr/internal/outbox"
	"github.com/klppl/klistr/internal/server"
	gonostr "github.com/nbd-wtf/go-nostr"
)

// relayManagerAdapter satisfies server.RelayManager by delegating to Publisher and RelayPool.
// It also persists relay list changes to the DB so they survive restarts.
type relayManagerAdapter struct {
	publisher *nostrpkg.Publisher
	pool      *nostrpkg.RelayPool
	store     *db.Store
	queue     *outbox.Queue
}

func (a *relayManagerAdapter) Relays() []string { return a.publisher.Relays() }

func (a *relayManagerAdapter) RelayStatuses() []nostrpkg.RelayStatus {
	return a.publisher.RelayStatuses()
}

func (a *relayManagerAdapter) AddRelay(url string) bool {
	added := a.publisher.AddRelay(url)
	if added {
		a.pool.AddRelay(url)
		a.persist()
	}
	return added
}

func (a *relayManagerAdapter) RemoveRelay(url string) bool {
	removed := a.publisher.RemoveRelay(url)
	if removed {
		a.pool.RemoveRelay(url)
		a.persist()
	}
	return removed
}

func (a *relayManagerAdapter) ResetCircuit(url string) { a.publisher.ResetCircuit(url) }

func (a *relayManagerAdapter) ResetCircuitWithRetry(url string) (int64, error) {
	a.publisher.ResetCircuit(url)
	if a.queue != nil {
		return a.queue.RetryDeadForDest(url)
	}
	return 0, nil
}

func (a *relayManagerAdapter) TestRelay(ctx context.Context, url string) error {
	tctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	relay, err := gonostr.RelayConnect(tctx, url)
	if err != nil {
		return err
	}
	relay.Close()
	return nil
}

func (a *relayManagerAdapter) persist() {
	relays := a.publisher.Relays()
	if err := a.store.SetKV("nostr_relays", strings.Join(relays, ",")); err != nil {
		slog.Warn("failed to persist relay list", "error", err)
	}
}

// inboxStoreAdapter satisfies ap.InboxStore on top of the actor_inboxes table.
type inboxStoreAdapter struct{ store *db.Store }

func (a inboxStoreAdapter) LookupInboxes(actorURLs []string) (map[string]ap.InboxRecord, error) {
	rows, err := a.store.GetActorInboxes(actorURLs)
	if err != nil {
		return nil, err
	}
	recs := make(map[string]ap.InboxRecord, len(rows))
	for actorURL, row := range rows {
		recs[actorURL] = ap.InboxRecord{Inbox: row.Inbox, SharedInbox: row.SharedInbox, FetchedAt: row.UpdatedAt}
	}
	return recs, nil
}

func (a inboxStoreAdapter) SaveInbox(actorURL string, rec ap.InboxRecord) error {
	return a.store.SetActorInbox(actorURL, rec.Inbox, rec.SharedInbox)
}

func (a inboxStoreAdapter) ForgetInbox(actorURL string) error {
	return a.store.DeleteActorInbox(actorURL)
}

// followPublisherAdapter satisfies server.FollowPublisher by delegating to
// the Nostr Signer (for signing) and Publisher (for relay delivery).
type followPublisherAdapter struct {
	signer    *nostrpkg.Signer
	publisher *nostrpkg.Publisher
}

func (a *followPublisherAdapter) SignAsUser(event *gonostr.Event) error {
	return a.signer.SignAsUser(event)
}
func (a *followPublisherAdapter) Sign(event *gonostr.Event, actorID string) error {
	return a.signer.Sign(event, actorID)
}
func (a *followPublisherAdapter) Publish(ctx context.Context, event *gonostr.Event) error {
	return a.publisher.Publish(ctx, event)
}

func main() {
	// Health check mode: invoked by the Docker healthcheck as "/klistr -health".
	// Runs before config.Load() so it works even without NOSTR_PRIVATE_KEY set
	// in the exec context. Exits 0 on HTTP 200, 1 on any error.
	if len(os.Args) > 1 && (os.Args[1] == "-health" || os.Args[1] == "--health") {
		port := os.Getenv("PORT")
		if port == "" {
			port = "8000"
		}
		resp, err := http.Get("http://localhost:" + port + "/api/healthcheck")
		if err != nil {
			fmt.Fprintln(os.Stderr, "unhealthy:", err)
			os.Exit(1)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "unhealthy: HTTP %d\n", resp.StatusCode)
		os.Exit(1)
	}

	// Structured JSON logging. When WEB_ADMIN is set, a LogBroadcaster wraps
	// os.Stdout so the live log stream at /web/log/stream can fan out entries.
	logLevel := slog.LevelInfo
	if os.Getenv("LOG_LEVEL") == "debug" {
		logLevel = slog.LevelDebug
	}
	var logBroadcaster *server.LogBroadcaster
	var logOut io.Writer = os.Stdout
	if os.Getenv("WEB_ADMIN") != "" {
		lb := server.NewLogBroadcaster(os.Stdout)
		logBroadcaster = lb
		logOut = lb
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(logOut, &slog.HandlerOptions{
		Level: logLevel,
	})))

	slog.Info("starting klistr bridge", "version", "1.0.0")

	// ─── Configuration ────────────────────────────────────────────────────────
	cfg := config.Load()
	if err := cfg.Validate(); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
	slog.Info("config loaded",
		"domain", cfg.LocalDomain,
		"relays", cfg.NostrRelays,
		"database", cfg.DatabaseURL,
		"username", cfg.NostrUsername,
		"pubkey", cfg.NostrPublicKey[:8],
	)

	// ─── Tunable constants ────────────────────────────────────────────────────
	// Applied before any component is created so they take effect from the start.
	ap.SetObjectCacheTTL(cfg.APCacheTTL)
	nostrpkg.SetCircuitBreakerThreshold(cfg.RelayCBThreshold)

	// ─── Database ─────────────────────────────────────────────────────────────
	store, err := db.Open(cfg.DatabaseURL)
	if err != nil {
		slog.Error("failed to open database", "error", err, "url", cfg.DatabaseURL)
		os.Exit(1)
	}
	defer store.Close()

	if err := store.Migrate(); err != nil {
		slog.Error("database migration failed", "error", err)
		os.Exit(1)
	}

	// ─── Relay list: prefer DB-persisted override over env ────────────────────
	// Relay list changes made via /web admin UI are stored in kv["nostr_relays"].
	// Re-validate each entry — an old/manually-edited DB row mustn't smuggle in
	// an insecure ws:// URL (or any other scheme) without going through the
	// admin handler's validation.
	if saved, ok := store.GetKV("nostr_relays"); ok && saved != "" {
		var overrides []string
		for _, candidate := range strings.Split(saved, ",") {
			candidate = strings.TrimSpace(candidate)
			if candidate == "" {
				continue
			}
			if !nostrpkg.IsValidRelayURL(candidate) {
				slog.Warn("dropping persisted relay URL: validation failed", "relay", candidate)
				continue
			}
			overrides = append(overrides, candidate)
		}
		if len(overrides) > 0 {
			cfg.NostrRelays = overrides
			slog.Info("using persisted relay list", "relays", cfg.NostrRelays)
		}
	}

	// ─── Settings KV overrides ────────────────────────────────────────────────
	// Settings changed via /web admin UI are persisted in the KV table.
	// On startup, load them to override env-var values.
	if v, ok := store.GetKV("setting_show_source_link"); ok && v != "" {
		cfg.ShowSourceLink = v == "true"
	}
	autoAcceptFollowsVal := true // default: auto-accept
	if v, ok := store.GetKV("setting_auto_accept_follows"); ok && v != "" {
		autoAcceptFollowsVal = v == "true"
	}
	if v, ok := store.GetKV("setting_display_name"); ok {
		cfg.NostrDisplayName = v
	}
	if v, ok := store.GetKV("setting_summary"); ok {
		cfg.NostrSummary = v
	}
	if v, ok := store.GetKV("setting_picture"); ok {
		cfg.NostrPicture = v
	}
	if v, ok := store.GetKV("setting_banner"); ok {
		cfg.NostrBanner = v
	}
	if v, ok := store.GetKV("setting_external_base_url"); ok && v != "" {
		cfg.ExternalBaseURL = v
	}
	if v, ok := store.GetKV("setting_zap_pubkey"); ok {
		cfg.ZapPubkey = v
	}
	if v, ok := store.GetKV("setting_zap_split"); ok && v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			cfg.ZapSplit = f
		}
	}

	// ─── Outbox Queue ────────────────────────────────────────────────────────
	outboxQueue := outbox.NewQueue(store.DB(), store.Driver())
	enqueuer := &outbox.EnqueueAdapter{Queue: outboxQueue}

	// Shared atomic bools — updated live by the admin settings API.
	showSourceLink := &atomic.Bool{}
	showSourceLink.Store(cfg.ShowSourceLink)
	autoAcceptFollowsBool := &atomic.Bool{}
	autoAcceptFollowsBool.Store(autoAcceptFollowsVal)

	// ─── RSA Key Pair (auto-generated if missing) ─────────────────────────────
	keyPair, err := ap.LoadOrGenerateKeyPair(cfg.RSAPrivateKeyPath, cfg.RSAPublicKeyPath)
	if err != nil {
		slog.Error("failed to load/generate RSA key pair", "error", err)
		os.Exit(1)
	}
	slog.Info("RSA key pair ready")

	// ─── Nostr Signer ─────────────────────────────────────────────────────────
	signer := nostrpkg.NewSigner(cfg.NostrPrivateKey, cfg.NostrPublicKey)

	// ─── Nostr Publisher ──────────────────────────────────────────────────────
	publisher := nostrpkg.NewPublisher(cfg.NostrRelays)
	publisher.Enqueuer = enqueuer

	// ─── AP Transmute Context ─────────────────────────────────────────────────
	localActorURL := cfg.BaseURL("/users/" + cfg.NostrUsername)
	tc := &ap.TransmuteContext{
		LocalDomain:   cfg.LocalDomain,
		LocalActorURL: localActorURL,
		PublicKeyPem:  keyPair.PublicPEM,
		GetAPIDForObject: func(nostrID string) (string, bool) {
			return store.GetAPIDForObject(nostrID)
		},
	}

	// ─── AP Federator ─────────────────────────────────────────────────────────
	federator := &ap.Federator{
		LocalDomain: cfg.LocalDomain,
		KeyID:       localActorURL + "#main-key",
		PrivateKey:  keyPair.Private,
		Concurrency: cfg.APFederationConcurrency,
		GetFollowers: func(actorURL string) ([]string, error) {
			return store.GetFollowers(actorURL)
		},
		Enqueuer: enqueuer,
		Inboxes:  inboxStoreAdapter{store: store},
	}

	// ─── AP Handler (incoming ActivityPub → Nostr) ────────────────────────────
	apHandler := &ap.APHandler{
		LocalDomain:       cfg.LocalDomain,
		LocalActorURL:     localActorURL,
		Signer:            signer,
		Publisher:         publisher,
		Store:             store,
		Federator:         federator,
		NostrRelay:        cfg.PrimaryRelay(),
		ShowSourceLink:    showSourceLink,
		AutoAcceptFollows: autoAcceptFollowsBool,
	}

	// ─── Nostr Handler (incoming Nostr → ActivityPub) ─────────────────────────
	// RelayUpdater is assigned below, after pool is created (they are mutually dependent).
	nostrHandler := &nostrpkg.Handler{
		TC:        tc,
		Federator: federator,
		Store:     store,
	}

	// Wire mute sync interfaces.
	nostrHandler.MuteStore = store

	// ─── Graceful shutdown ────────────────────────────────────────────────────
	ctx, cancel := signal.NotifyContext(context.Background(),
		syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// ─── Bluesky bridge (optional) ────────────────────────────────────────────
	var bskyTrigger chan struct{}
	var activeBskyClient *bsky.Client
	if cfg.BskyEnabled() {
		bskyClient := bsky.NewClient(cfg.BskyIdentifier, cfg.BskyAppPassword)
		bskyClient.PDSURL = cfg.BskyPDSURL // override default bsky.social for third-party PDS
		if err := bskyClient.Authenticate(ctx); err != nil {
			slog.Warn("bsky auth failed, bridge disabled", "error", err)
		} else {
			activeBskyClient = bskyClient
			nostrHandler.BskyPoster = &bsky.Poster{
				Client:          bskyClient,
				Store:           store,
				LocalDomain:     cfg.LocalDomain,
				ExternalBaseURL: cfg.ExternalBaseURL,
				Enqueuer:        enqueuer,
			}
			bskyTrigger = make(chan struct{}, 1)
			poller := &bsky.Poller{
				Client:         bskyClient,
				Publisher:      publisher,
				Signer:         signer,
				Store:          store,
				LocalPubKey:    cfg.NostrPublicKey,
				LocalActorURL:  localActorURL,
				LocalDomain:    cfg.LocalDomain,
				Interval:       cfg.BskyPollInterval,
				ShowSourceLink: showSourceLink,
				BridgeTimeline: cfg.BskyBridgeTimeline,
				TriggerCh:      bskyTrigger,
			}
			go poller.Start(ctx)
			nostrHandler.BskyMuter = bskyClient
			slog.Info("bsky bridge enabled", "identifier", cfg.BskyIdentifier)
		}
	}

	// ─── Account Profile Resyncer ─────────────────────────────────────────────
	resyncTrigger := make(chan struct{}, 1)
	resyncer := &ap.AccountResyncer{
		Signer:      signer,
		Publisher:   publisher,
		Store:       store,
		LocalDomain: cfg.LocalDomain,
		Interval:    cfg.ResyncInterval,
		TriggerCh:   resyncTrigger,
	}
	go resyncer.Start(ctx)

	// ─── Start relay subscription ─────────────────────────────────────────────
	pool := nostrpkg.NewRelayPool(cfg.NostrRelays, cfg.NostrRelays, cfg.NostrPublicKey, nostrHandler.Handle)
	go pool.Start(ctx)

	// Wire relay manager now that pool exists. Shared between nostrHandler (kind-10002
	// inbound relay list sync) and the HTTP server (admin UI relay management).
	relayMgr := &relayManagerAdapter{publisher: publisher, pool: pool, store: store, queue: outboxQueue}
	nostrHandler.RelayUpdater = relayMgr

	// ─── Outbox Worker Pool ──────────────────────────────────────────────────
	// PollInterval is just the fallback for retried items whose next_retry_at
	// lies in the future. New enqueues wake workers instantly via Notifier
	// (set below), so we don't need an aggressive poll cadence.
	workerPool := outbox.NewWorkerPool(outboxQueue, outbox.WorkerPoolConfig{
		APWorkers:    2,
		RelayWorkers: 1,
		BskyWorkers:  1,
		PollInterval: 5 * time.Second,
	})
	enqueuer.Notifier = workerPool

	// AP delivery worker: deserializes payload and calls DeliverActivity.
	// - Applies the federator's per-origin rate limit BEFORE the HTTP call so
	//   federationHostRate is actually enforced when delivery flows through
	//   the outbox (the inline limiter in Federate doesn't run on the
	//   enqueued path).
	// - Non-retryable HTTP statuses (4xx except 408/429) come back wrapped in
	//   ap.ErrPermanent; map to outbox.ErrPermanentFailure so the row dead-
	//   letters immediately instead of burning all max_attempts on a status
	//   that will never change.
	workerPool.RegisterDeliverer("ap", func(ctx context.Context, item outbox.Item) error {
		var activity map[string]interface{}
		if err := json.Unmarshal([]byte(item.Payload), &activity); err != nil {
			return fmt.Errorf("unmarshal AP activity: %w", err)
		}
		if err := federator.RateLimitWait(ctx, item.DestURL); err != nil {
			// ctx cancelled or limiter rejected — retry on the next claim.
			return err
		}
		err := ap.DeliverActivity(ctx, item.DestURL, activity, federator.KeyID, keyPair.Private)
		if err != nil && errors.Is(err, ap.ErrPermanent) {
			// The stored inbox may be stale (actor moved or deleted): drop it
			// so the next fan-out re-fetches the actor.
			if _, delErr := store.DeleteActorInboxesByURL(item.DestURL); delErr != nil {
				slog.Debug("failed to drop stored inbox after permanent failure", "inbox", item.DestURL, "error", delErr)
			}
			return fmt.Errorf("%w: %s", outbox.ErrPermanentFailure, err)
		}
		return err
	})

	// Relay delivery worker: deserializes event and publishes to one relay.
	workerPool.RegisterDeliverer("relay", func(ctx context.Context, item outbox.Item) error {
		// Fast-fail: if the circuit is open, reschedule without burning an attempt.
		if publisher.IsCircuitOpen(item.DestURL) {
			return outbox.ErrCircuitOpen
		}
		var event gonostr.Event
		if err := json.Unmarshal([]byte(item.Payload), &event); err != nil {
			return fmt.Errorf("unmarshal nostr event: %w", err)
		}

		// Fast-fail: if this relay is already known to restrict this kind, drop the
		// item quietly. The restriction was logged once when first learned, so a
		// per-item warning here would just flood the log when a backlog drains.
		if !publisher.IsKindAllowed(item.DestURL, event.Kind) {
			return fmt.Errorf("%w: relay restricts kind %d", outbox.ErrDropSilently, event.Kind)
		}

		publishCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		for result := range publisher.GetPool().PublishMany(publishCtx, []string{item.DestURL}, event) {
			publisher.RecordRelayResult(result.RelayURL, result.Error)
			if result.Error != nil {
				// If the error is a kind-restriction policy rejection, return permanent failure
				// so the worker dead-letters it immediately instead of retrying.
				msg := result.Error.Error()
				if strings.Contains(msg, "blocked: kind") && strings.Contains(msg, "is not allowed") {
					return fmt.Errorf("%w: %v", outbox.ErrPermanentFailure, result.Error)
				}
				return result.Error
			}
		}
		return nil
	})

	// Bluesky delivery worker: deserializes event and calls HandleDirect.
	if activeBskyClient != nil {
		bskyPoster := nostrHandler.BskyPoster.(*bsky.Poster)
		workerPool.RegisterDeliverer("bsky", func(ctx context.Context, item outbox.Item) error {
			var payload struct {
				Kind    int            `json:"kind"`
				EventID string         `json:"event_id"`
				Event   *gonostr.Event `json:"event"`
			}
			if err := json.Unmarshal([]byte(item.Payload), &payload); err != nil {
				return fmt.Errorf("unmarshal bsky payload: %w", err)
			}
			return bskyPoster.HandleDirect(ctx, payload.Event)
		})
	}

	workerPool.Start(ctx)

	// ─── Outbox Cleanup ──────────────────────────────────────────────────────
	go func() {
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				removed, err := outboxQueue.Cleanup(48*time.Hour, 168*time.Hour)
				if err != nil {
					slog.Warn("outbox cleanup error", "error", err)
				} else if removed > 0 {
					slog.Info("outbox cleanup", "removed", removed)
				}
			}
		}
	}()

	// ─── Audit Log Cleanup ───────────────────────────────────────────────────
	// Keep ~90 days of admin-action history; older rows are deleted daily so
	// the audit_log table doesn't grow without bound on long-lived deployments.
	go func() {
		const auditLogRetention = 90 * 24 * time.Hour
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				removed, err := store.CleanupAuditLog(auditLogRetention)
				if err != nil {
					slog.Warn("audit log cleanup error", "error", err)
				} else if removed > 0 {
					slog.Info("audit log cleanup", "removed", removed)
				}
			}
		}
	}()

	// ─── Start HTTP server ────────────────────────────────────────────────────
	srv := server.New(cfg, store, keyPair, apHandler, store, signer)
	if logBroadcaster != nil {
		srv.SetLogBroadcaster(logBroadcaster)
	}
	if bskyTrigger != nil {
		srv.SetBskyTrigger(bskyTrigger)
	}
	if activeBskyClient != nil {
		srv.SetBskyClient(activeBskyClient)
	}
	srv.SetResyncTrigger(resyncTrigger)
	srv.SetFollowPublisher(&followPublisherAdapter{signer: signer, publisher: publisher})
	srv.SetRelayManager(relayMgr)
	srv.SetOutboxStats(func() (pending, claimed, done, dead int, err error) {
		stats, err := outboxQueue.Stats()
		if err != nil {
			return 0, 0, 0, 0, err
		}
		return stats.Pending, stats.Claimed, stats.Done, stats.Dead, nil
	})
	srv.SetShowSourceLink(showSourceLink)
	srv.SetAutoAcceptFollows(autoAcceptFollowsBool)
	srv.Start(ctx) // blocks until ctx is cancelled

	slog.Info("klistr bridge stopped")
}
