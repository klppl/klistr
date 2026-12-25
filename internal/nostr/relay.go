package nostr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klppl/klistr/internal/kvkeys"
	"github.com/nbd-wtf/go-nostr"
)

// IsValidRelayURL reports whether u is acceptable for use as a Nostr relay
// endpoint. wss:// is always accepted. ws:// is accepted only when the host is
// a loopback address (localhost / 127.0.0.1 / ::1) so local-dev setups still
// work, but plaintext relays on the public network are rejected.
func IsValidRelayURL(u string) bool {
	u = strings.TrimSpace(u)
	if u == "" {
		return false
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Host == "" {
		return false
	}
	switch parsed.Scheme {
	case "wss":
		return true
	case "ws":
		host := parsed.Hostname()
		return host == "localhost" || host == "127.0.0.1" || host == "::1"
	default:
		return false
	}
}

// PublishEnqueuer is an optional interface for persisting outbound relay
// deliveries via the outbox queue.
type PublishEnqueuer interface {
	EnqueueRelay(destURL, payload string, priority int, sourceEventID string) error
}

// EventHandler is a function that processes a Nostr event.
type EventHandler func(ctx context.Context, event *nostr.Event)

const (
	cbCooldown            = 5 * time.Minute
	relayEventConcurrency = 20
)

// cbThreshold is a var (not const) so it can be overridden at startup via
// SetCircuitBreakerThreshold for deployments that need a different sensitivity.
var cbThreshold = 3 // consecutive failures before circuit opens

// SetCircuitBreakerThreshold sets the number of consecutive publish failures
// required before a relay's circuit breaker opens. Call once at startup,
// before any Publisher is created, to override the default of 3.
func SetCircuitBreakerThreshold(n int) {
	if n > 0 {
		cbThreshold = n
	}
}

// quarantineAfter is how long a relay may fail continuously before it is
// auto-disabled ("quarantined"). A quarantined relay is skipped for both
// publishing and enqueuing — so a permanently-dead relay can't grow an outbox
// backlog — until it is manually re-enabled (ResetCircuit, e.g. the /web reset
// button) or a restart gives it a fresh attempt. Overridable in tests.
var quarantineAfter = 1 * time.Hour

// relayCircuit is a per-relay circuit breaker.
type relayCircuit struct {
	mu               sync.Mutex
	failCount        int
	openedAt         time.Time
	open             bool
	permanentOpen    bool             // true when relay requires PoW; stays open until manual reset
	quarantined      bool             // true when auto-disabled after sustained failure; stays open until manual reset
	unreachableSince time.Time        // start of the current continuous-failure streak; zero when healthy
	restrictedKinds  map[int]struct{} // kind -> exists
}

// isOpen returns true when the circuit is open (relay should be bypassed).
func (cb *relayCircuit) isOpen() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.permanentOpen || cb.quarantined {
		return true
	}
	if !cb.open {
		return false
	}
	if time.Since(cb.openedAt) >= cbCooldown {
		cb.open = false
		cb.failCount = 0
		return false
	}
	return true
}

// isDisabled reports whether the relay is disabled until manual reset — either
// a PoW lock or an auto-quarantine. Disabled relays are skipped when enqueuing
// so a dead relay can't accumulate an outbox backlog.
func (cb *relayCircuit) isDisabled() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.permanentOpen || cb.quarantined
}

// isKindAllowed returns true if the given Nostr kind is NOT currently
// known to be restricted by this relay.
func (cb *relayCircuit) isKindAllowed(kind int) bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.restrictedKinds == nil {
		return true
	}
	_, restricted := cb.restrictedKinds[kind]
	return !restricted
}

// recordKindRestriction marks a kind as restricted by this relay.
func (cb *relayCircuit) recordKindRestriction(kind int) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.restrictedKinds == nil {
		cb.restrictedKinds = make(map[int]struct{})
	}
	cb.restrictedKinds[kind] = struct{}{}
}

// openForPoW permanently opens the circuit for a relay that requires proof-of-work.
// The circuit stays open until reset() is called (e.g. via the admin UI).
func (cb *relayCircuit) openForPoW() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.open = true
	cb.permanentOpen = true
	cb.openedAt = time.Now()
	cb.failCount = cbThreshold
}

// recordFailure increments the counter, opens the circuit at threshold, and
// auto-quarantines the relay once it has been failing continuously for longer
// than quarantineAfter. The streak is tracked via unreachableSince, which is
// set on the first failure and cleared only by a success — so it spans the
// open→cooldown→half-open→fail cycles of a sustained outage. Returns whether
// the circuit just opened and whether it was just quarantined (mutually
// exclusive; quarantine takes precedence).
func (cb *relayCircuit) recordFailure() (opened, quarantined bool) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.unreachableSince.IsZero() {
		cb.unreachableSince = time.Now()
	}
	cb.failCount++
	if !cb.permanentOpen && !cb.quarantined && time.Since(cb.unreachableSince) >= quarantineAfter {
		cb.open = true
		cb.quarantined = true
		cb.openedAt = time.Now()
		return false, true
	}
	if !cb.open && cb.failCount >= cbThreshold {
		cb.open = true
		cb.openedAt = time.Now()
		return true, false
	}
	return false, false
}

// recordSuccess resets all transient failure state (not the PoW/quarantine
// locks, which a success can't reach since they bypass delivery). Returns true
// if the circuit was open.
func (cb *relayCircuit) recordSuccess() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	was := cb.open || cb.failCount > 0
	cb.open = false
	cb.failCount = 0
	cb.unreachableSince = time.Time{}
	return was
}

// reset forcefully clears the circuit breaker state, including any permanent PoW
// lock or auto-quarantine.
func (cb *relayCircuit) reset() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.open = false
	cb.permanentOpen = false
	cb.quarantined = false
	cb.unreachableSince = time.Time{}
	cb.failCount = 0
}

// RelayStatus describes a relay and its circuit-breaker state.
type RelayStatus struct {
	URL               string `json:"url"`
	CircuitOpen       bool   `json:"circuit_open"`
	Quarantined       bool   `json:"quarantined,omitempty"`
	FailCount         int    `json:"fail_count"`
	CooldownRemaining int    `json:"cooldown_remaining_secs,omitempty"`
}

func (cb *relayCircuit) status(url string) RelayStatus {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	open := cb.permanentOpen || cb.quarantined || (cb.open && time.Since(cb.openedAt) < cbCooldown)
	var remaining int
	if open && !cb.permanentOpen && !cb.quarantined {
		r := cbCooldown - time.Since(cb.openedAt)
		if r > 0 {
			remaining = int(r.Seconds())
		}
	}
	return RelayStatus{
		URL:               url,
		CircuitOpen:       open,
		Quarantined:       cb.quarantined,
		FailCount:         cb.failCount,
		CooldownRemaining: remaining,
	}
}

// ─── RelayPool ────────────────────────────────────────────────────────────────

// CursorStore persists the subscription cursor across restarts. db.Store
// satisfies it.
type CursorStore interface {
	GetKV(key string) (string, bool)
	SetKV(key, value string) error
}

// maxCatchUp bounds how far back a restarted subscription reaches. Events the
// user published during a shorter outage are bridged on startup; after a longer
// one, only the last maxCatchUp is replayed so a long-dead bridge doesn't
// flood the Fediverse and Bluesky with weeks of old posts.
const maxCatchUp = 24 * time.Hour

// RelayPool manages read-relay subscriptions for a single Nostr author.
type RelayPool struct {
	mu           sync.RWMutex
	readRelays   []string
	authorPubKey string
	handler      EventHandler
	sem          chan struct{}
	restartCh    chan struct{} // closed/sent when relay list changes

	// Cursor, when set before Start, persists the created_at of the newest
	// event seen, so a restart resumes where the last run stopped instead of
	// skipping everything published in between. Optional.
	Cursor CursorStore

	// lastSeen is the created_at of the newest event received; zero until the
	// first one. Only the subscription goroutine touches it.
	lastSeen nostr.Timestamp
}

// NewRelayPool creates a relay pool that subscribes to events from authorPubKey.
// The writeRelays parameter is accepted for API compatibility but unused (Publisher handles writes).
func NewRelayPool(readRelays, _ []string, authorPubKey string, handler EventHandler) *RelayPool {
	return &RelayPool{
		readRelays:   append([]string{}, readRelays...),
		authorPubKey: authorPubKey,
		handler:      handler,
		sem:          make(chan struct{}, relayEventConcurrency),
		restartCh:    make(chan struct{}, 1),
	}
}

// AddRelay adds a relay to the read list and triggers an immediate subscription restart.
// Returns false if the relay is already present.
func (rp *RelayPool) AddRelay(url string) bool {
	rp.mu.Lock()
	for _, r := range rp.readRelays {
		if r == url {
			rp.mu.Unlock()
			return false
		}
	}
	rp.readRelays = append(rp.readRelays, url)
	rp.mu.Unlock()
	select {
	case rp.restartCh <- struct{}{}:
	default:
	}
	return true
}

// RemoveRelay removes a relay from the read list and triggers a restart.
// Returns false if the relay was not in the list.
func (rp *RelayPool) RemoveRelay(url string) bool {
	rp.mu.Lock()
	for i, r := range rp.readRelays {
		if r == url {
			rp.readRelays = append(rp.readRelays[:i], rp.readRelays[i+1:]...)
			rp.mu.Unlock()
			select {
			case rp.restartCh <- struct{}{}:
			default:
			}
			return true
		}
	}
	rp.mu.Unlock()
	return false
}

// Relays returns a copy of the current read relay list.
func (rp *RelayPool) Relays() []string {
	rp.mu.RLock()
	defer rp.mu.RUnlock()
	return append([]string{}, rp.readRelays...)
}

// startSince returns the lower bound of the first subscription: just past the
// stored cursor, but no further back than maxCatchUp; "now" when there is no
// cursor (first run).
func (rp *RelayPool) startSince(now nostr.Timestamp) nostr.Timestamp {
	if rp.Cursor == nil {
		return now
	}
	raw, ok := rp.Cursor.GetKV(kvkeys.NostrLastSeenAt)
	if !ok {
		return now
	}
	stored, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || stored <= 0 {
		return now
	}
	rp.lastSeen = nostr.Timestamp(stored)
	since := rp.lastSeen + 1
	if oldest := now - nostr.Timestamp(maxCatchUp/time.Second); since < oldest {
		since = oldest
	}
	return since
}

// markSeen advances the cursor to an event's created_at. A timestamp in the
// future is clamped to now, so a mis-dated event can't make the subscription
// skip everything published until its date.
func (rp *RelayPool) markSeen(createdAt, now nostr.Timestamp) {
	if createdAt > now {
		createdAt = now
	}
	if createdAt <= rp.lastSeen {
		return
	}
	rp.lastSeen = createdAt
	if rp.Cursor == nil {
		return
	}
	if err := rp.Cursor.SetKV(kvkeys.NostrLastSeenAt, strconv.FormatInt(int64(createdAt), 10)); err != nil {
		slog.Warn("failed to persist relay cursor", "error", err)
	}
}

// resumeSince returns the lower bound for a re-subscription: just past the
// newest event seen, or the previous bound when nothing has been seen yet.
// It never jumps to "now": that would skip whatever was published while the
// subscription was down.
func (rp *RelayPool) resumeSince(previous nostr.Timestamp) nostr.Timestamp {
	if rp.lastSeen >= previous {
		return rp.lastSeen + 1
	}
	return previous
}

// Start begins listening to the relay firehose. Blocks until ctx is cancelled.
func (rp *RelayPool) Start(ctx context.Context) {
	rp.mu.RLock()
	empty := len(rp.readRelays) == 0
	rp.mu.RUnlock()
	if empty {
		slog.Warn("no read relays configured; relay firehose is disabled")
		<-ctx.Done()
		return
	}

	pool := nostr.NewSimplePool(ctx)
	since := rp.startSince(nostr.Now())
	if rp.lastSeen > 0 {
		slog.Info("resuming relay subscription from stored cursor", "since", since.Time().UTC().Format(time.RFC3339))
	}

	for {
		rp.mu.RLock()
		relays := append([]string{}, rp.readRelays...)
		rp.mu.RUnlock()

		select {
		case <-ctx.Done():
			return
		default:
		}

		slog.Info("starting relay firehose", "relays", relays, "author", rp.authorPubKey[:8])

		filters := nostr.Filters{{
			Kinds:   []int{0, 1, 3, 5, 6, 7, 1068, 9735, 10000, 10002, 30023},
			Authors: []string{rp.authorPubKey},
			Since:   &since,
			Limit:   0,
		}}

		subCtx, subCancel := context.WithCancel(ctx)
		immediateRestart := make(chan struct{}, 1)

		// Forward relay-list-change signals to immediateRestart and cancel the subscription.
		go func() {
			select {
			case <-rp.restartCh:
				select {
				case immediateRestart <- struct{}{}:
				default:
				}
				subCancel()
			case <-subCtx.Done():
			}
		}()

		for ev := range pool.SubMany(subCtx, relays, filters) {
			if ev.Event == nil {
				continue
			}
			event := ev.Event
			// Wait for a handler slot instead of dropping the event: these are
			// the user's own posts, and a burst (catch-up after a restart) is
			// exactly when all slots are busy.
			select {
			case rp.sem <- struct{}{}:
			case <-ctx.Done():
				subCancel()
				return
			}
			rp.markSeen(event.CreatedAt, nostr.Now())
			go func() {
				defer func() { <-rp.sem }()
				defer func() {
					if r := recover(); r != nil {
						slog.Error("panic in event handler", "panic", r)
					}
				}()
				rp.handler(ctx, event)
			}()
		}
		subCancel()

		select {
		case <-ctx.Done():
			return
		default:
		}

		// Relay list changed: restart immediately without the reconnect delay.
		select {
		case <-immediateRestart:
			slog.Info("relay list updated, resubscribing", "relays", rp.Relays())
			since = rp.resumeSince(since)
			continue
		default:
		}

		// Normal connection drop: wait before reconnecting.
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
			slog.Info("reconnecting to relay firehose")
			since = rp.resumeSince(since)
		}
	}
}

// ─── Publisher ────────────────────────────────────────────────────────────────

// Publisher publishes Nostr events to write relays with per-relay circuit breakers.
// A circuit opens after cbThreshold consecutive failures and stays open for cbCooldown,
// preventing repeated connection attempts to unreachable relays.
type Publisher struct {
	mu       sync.RWMutex
	relays   []string
	circuits map[string]*relayCircuit
	pool     *nostr.SimplePool
	poolOnce sync.Once
	// Enqueuer routes publish calls through the outbox queue. Required.
	Enqueuer PublishEnqueuer
}

// NewPublisher creates a new Publisher.
func NewPublisher(writeRelays []string) *Publisher {
	circuits := make(map[string]*relayCircuit, len(writeRelays))
	for _, r := range writeRelays {
		circuits[r] = &relayCircuit{}
	}
	return &Publisher{
		relays:   append([]string{}, writeRelays...),
		circuits: circuits,
	}
}

// AddRelay adds a relay to the write list. Returns false if already present.
func (p *Publisher) AddRelay(url string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range p.relays {
		if r == url {
			return false
		}
	}
	p.relays = append(p.relays, url)
	p.circuits[url] = &relayCircuit{}
	return true
}

// RemoveRelay removes a relay from the write list. Returns false if not found.
func (p *Publisher) RemoveRelay(url string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, r := range p.relays {
		if r == url {
			p.relays = append(p.relays[:i], p.relays[i+1:]...)
			delete(p.circuits, url)
			return true
		}
	}
	return false
}

// Relays returns a copy of the current write relay list.
func (p *Publisher) Relays() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]string{}, p.relays...)
}

// RelayStatuses returns the circuit-breaker state for all configured relays.
func (p *Publisher) RelayStatuses() []RelayStatus {
	p.mu.RLock()
	relays := append([]string{}, p.relays...)
	circuits := make(map[string]*relayCircuit, len(p.circuits))
	for k, v := range p.circuits {
		circuits[k] = v
	}
	p.mu.RUnlock()

	statuses := make([]RelayStatus, 0, len(relays))
	for _, url := range relays {
		if cb, ok := circuits[url]; ok {
			statuses = append(statuses, cb.status(url))
		} else {
			statuses = append(statuses, RelayStatus{URL: url})
		}
	}
	return statuses
}

// ResetCircuit clears the circuit-breaker state for a specific relay.
func (p *Publisher) ResetCircuit(url string) {
	p.mu.RLock()
	cb := p.circuits[url]
	p.mu.RUnlock()
	if cb != nil {
		cb.reset()
		slog.Info("relay circuit breaker reset", "relay", url)
	}
}

// getCircuit returns or creates a circuit breaker for the given relay URL.
// Fast path: read lock when the circuit already exists (the common case for
// configured relays). Falls back to the write lock only on first sighting.
func (p *Publisher) getCircuit(url string) *relayCircuit {
	p.mu.RLock()
	cb, ok := p.circuits[url]
	p.mu.RUnlock()
	if ok {
		return cb
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if cb, ok := p.circuits[url]; ok {
		return cb
	}
	cb = &relayCircuit{}
	p.circuits[url] = cb
	return cb
}

// getPool returns the shared, lazily-initialised SimplePool.
func (p *Publisher) getPool() *nostr.SimplePool {
	p.poolOnce.Do(func() {
		p.pool = nostr.NewSimplePool(context.Background())
	})
	return p.pool
}

// errNoEnqueuer is returned by Publish when the Publisher was built without an
// outbox enqueuer. Delivery always goes through the outbox.
var errNoEnqueuer = errors.New("relay publish: no outbox enqueuer configured")

// Publish queues an event for delivery to every configured write relay. The
// outbox workers perform the actual relay publish (with retry and backoff), so
// a nil return means "queued", not "delivered".
func (p *Publisher) Publish(ctx context.Context, event *nostr.Event) error {
	if p.Enqueuer == nil {
		return errNoEnqueuer
	}

	p.mu.RLock()
	allRelays := append([]string{}, p.relays...)
	p.mu.RUnlock()

	if len(allRelays) == 0 {
		slog.Warn("no write relays configured; event not published", "id", event.ID, "kind", event.Kind)
		return nil
	}

	eventJSON, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("relay publish: marshal event: %w", err)
	}
	payload := string(eventJSON)
	priority := 1
	switch event.Kind {
	case 7, 6, 5:
		priority = 0
	case 0, 10002:
		priority = 2
	}
	for _, url := range allRelays {
		// Skip relays that are disabled until manual reset (PoW lock or
		// auto-quarantine). Enqueuing for a dead relay is what lets the outbox
		// backlog grow without bound, so never queue work we won't attempt.
		if p.getCircuit(url).isDisabled() {
			slog.Debug("skipping disabled relay for enqueue", "relay", url, "kind", event.Kind)
			continue
		}
		if !p.IsKindAllowed(url, event.Kind) {
			slog.Debug("skipping relay: kind not allowed", "relay", url, "kind", event.Kind)
			continue
		}
		if err := p.Enqueuer.EnqueueRelay(url, payload, priority, event.ID); err != nil {
			slog.Warn("relay publish: failed to enqueue", "relay", url, "error", err)
		}
	}
	return nil
}

// GetPool returns the underlying nostr.SimplePool for direct relay operations.
func (p *Publisher) GetPool() *nostr.SimplePool {
	return p.getPool()
}

// IsCircuitOpen returns true if the given relay's circuit breaker is open.
func (p *Publisher) IsCircuitOpen(relayURL string) bool {
	return p.getCircuit(relayURL).isOpen()
}

// IsKindAllowed returns true if the given relay is not known to restrict the kind.
func (p *Publisher) IsKindAllowed(relayURL string, kind int) bool {
	return p.getCircuit(relayURL).isKindAllowed(kind)
}

// RecordRelayResult updates the circuit breaker state for a relay after delivery.
func (p *Publisher) RecordRelayResult(relayURL string, err error) {
	cb := p.getCircuit(relayURL)
	if err == nil {
		cb.recordSuccess()
		return
	}
	if isPowRequired(err) {
		cb.openForPoW()
		return
	}

	if IsKindRestriction(err) {
		kind := -1
		parts := strings.Fields(err.Error())
		for i, part := range parts {
			if part == "kind" && i+1 < len(parts) {
				kind, _ = strconv.Atoi(parts[i+1])
				break
			}
		}
		if kind >= 0 {
			slog.Info("relay restriction learned", "relay", relayURL, "restricted_kind", kind)
			cb.recordKindRestriction(kind)
			return
		}
	}

	if !isPolicyRejection(err) {
		justOpened, justQuarantined := cb.recordFailure()
		if justQuarantined {
			slog.Warn("relay auto-disabled after sustained failure; re-enable via /web reset, or restart to retry",
				"relay", relayURL, "unreachable_for", quarantineAfter, "error", err)
		} else if justOpened {
			slog.Warn("relay circuit opened; will retry in 5 minutes", "relay", relayURL, "error", err)
		}
	}
}

// IsKindRestriction reports whether the relay rejected the event because it
// does not accept that event kind, e.g. "msg: blocked: kind 1 is not allowed".
// Retrying such a publish cannot succeed.
func IsKindRestriction(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "blocked: kind") && strings.Contains(msg, "is not allowed")
}

// isPowRequired returns true if the relay rejected the event due to a
// proof-of-work requirement (NIP-13). The relay error message contains "pow:".
func isPowRequired(err error) bool {
	return err != nil && strings.Contains(err.Error(), "pow:")
}

// isPolicyRejection returns true if the relay rejected the event with a NIP-01
// machine-readable prefix indicating a static policy refusal.
func isPolicyRejection(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "msg: blocked:") || strings.Contains(msg, "msg: invalid:")
}
