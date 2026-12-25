package ap

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/klppl/klistr/internal/cache"
)

// Enqueuer is an optional interface for persisting outbound deliveries.
// When set on the Federator, activities are enqueued for later delivery
// by a worker pool instead of being delivered inline.
type Enqueuer interface {
	EnqueueAP(destURL, payload string, priority int, sourceEventID string) error
}

// federationLimiterCapacity bounds the per-origin rate-limiter cache. A
// large Mastodon-style fanout rarely touches more than a few hundred distinct
// servers; 1000 is comfortably above that and prevents unbounded memory growth.
const federationLimiterCapacity = 1000

// inboxMaxAge is how long a stored actor inbox is trusted before the actor is
// re-fetched. Inboxes almost never change; a stale one is also dropped as soon
// as a delivery to it fails permanently (the AP outbox deliverer in main.go).
const inboxMaxAge = 7 * 24 * time.Hour

// InboxRecord is a remote actor's delivery addresses as last fetched.
type InboxRecord struct {
	Inbox       string
	SharedInbox string // empty when the actor's server has none
	FetchedAt   time.Time
}

// InboxStore persists actor inboxes so fan-out does not have to re-fetch every
// recipient's actor document.
type InboxStore interface {
	// LookupInboxes returns the stored records for the given actor URLs.
	// Actors without a record are absent from the map.
	LookupInboxes(actorURLs []string) (map[string]InboxRecord, error)
	SaveInbox(actorURL string, rec InboxRecord) error
	ForgetInbox(actorURL string) error
}

// Federator handles outbound federation of AP activities.
type Federator struct {
	LocalDomain string
	KeyID       string // e.g. "https://example.com/actor#main-key"
	PrivateKey  *rsa.PrivateKey
	// GetFollowers returns AP follower IDs for a local AP actor URL.
	GetFollowers func(actorURL string) ([]string, error)
	// Concurrency caps simultaneous outbound HTTP requests. 0 uses the package default (10).
	Concurrency int
	// Enqueuer routes deliveries through the outbox queue. Required.
	Enqueuer Enqueuer
	// Inboxes persists resolved actor inboxes. Optional: when nil every
	// recipient's actor is fetched (subject to the in-memory object cache).
	Inboxes InboxStore

	// perHostLimiter holds per-origin *rate.Limiter values, bounded so that
	// a long-running bridge that touches many distinct origins doesn't leak
	// memory. limiterInit makes the field lazy because Federator is often
	// built as a plain struct literal (not via a constructor).
	perHostLimiter     *cache.LRU[string, *rate.Limiter]
	perHostLimiterOnce sync.Once
}

// concurrency returns the effective concurrency limit for this Federator.
func (f *Federator) concurrency() int {
	if f.Concurrency > 0 {
		return f.Concurrency
	}
	return federationConcurrency
}

// federationConcurrency caps the number of concurrent outbound HTTP requests
// used for actor fetches (resolveInboxes).
const federationConcurrency = 10

// federationHostRate / federationHostBurst control how quickly we may deliver
// successive activities to a single remote origin.  2 req/s with a burst of 5
// is generous enough for normal fan-outs while preventing us from hammering a
// single server during a large follower spike.
const (
	federationHostRate  = rate.Limit(2) // tokens per second per remote origin
	federationHostBurst = 5
)

// RateLimitWait blocks until the per-origin rate limit for inbox permits one
// more delivery, or returns ctx.Err() if cancelled first. Use this from
// outbox-driven delivery (where the inline rate limit in Federate doesn't run)
// so federationHostRate is actually enforced in production.
func (f *Federator) RateLimitWait(ctx context.Context, inbox string) error {
	return f.hostLimiter(inbox).Wait(ctx)
}

// hostLimiter returns (creating if necessary) the per-origin rate limiter for
// the given inbox URL. The underlying LRU caps memory; an evicted origin just
// gets a fresh limiter (and full burst budget) next time we deliver to it.
func (f *Federator) hostLimiter(inbox string) *rate.Limiter {
	f.perHostLimiterOnce.Do(func() {
		f.perHostLimiter = cache.New[string, *rate.Limiter](federationLimiterCapacity)
	})
	origin := extractOrigin(inbox)
	if lim, ok := f.perHostLimiter.Get(origin); ok {
		return lim
	}
	lim := rate.NewLimiter(federationHostRate, federationHostBurst)
	f.perHostLimiter.Add(origin, lim)
	return lim
}

// Federate queues an activity for delivery to all relevant inboxes. It
// resolves follower lists and actor inboxes, then enqueues one outbox item per
// inbox; the outbox workers perform the signed HTTP POSTs.
func (f *Federator) Federate(ctx context.Context, activity map[string]interface{}) {
	id, _ := activity["id"].(string)
	activityType, _ := activity["type"].(string)

	recipients := f.collectRecipients(ctx, activity)
	inboxes := f.resolveInboxes(ctx, recipients)

	slog.Debug("federating activity",
		"id", id,
		"type", activityType,
		"inboxes", len(inboxes),
	)

	if f.Enqueuer == nil {
		slog.Warn("federation: no outbox enqueuer configured; activity dropped", "id", id, "type", activityType)
		return
	}

	payloadBytes, err := json.Marshal(activity)
	if err != nil {
		slog.Warn("federation: failed to marshal activity", "id", id, "error", err)
		return
	}
	payload := string(payloadBytes)
	for inbox := range inboxes {
		if err := f.Enqueuer.EnqueueAP(inbox, payload, f.priorityFor(activityType), id); err != nil {
			slog.Warn("federation: failed to enqueue", "inbox", inbox, "error", err)
		}
	}
	slog.Debug("federation enqueued",
		"id", id,
		"type", activityType,
		"inboxes", len(inboxes),
	)
}

// collectRecipients gathers all recipient IDs from the activity's to/cc fields,
// expanding follower collections.
func (f *Federator) collectRecipients(ctx context.Context, activity map[string]interface{}) map[string]struct{} {
	recipients := make(map[string]struct{})

	addList := func(key string) {
		if list, ok := activity[key].([]interface{}); ok {
			for _, v := range list {
				if s, ok := v.(string); ok {
					recipients[s] = struct{}{}
				}
			}
		}
		if list, ok := activity[key].([]string); ok {
			for _, s := range list {
				recipients[s] = struct{}{}
			}
		}
	}

	addList("to")
	addList("cc")

	// Expand followers collections.
	actorID, _ := activity["actor"].(string)
	followersCollection := actorID + "/followers"

	if _, ok := recipients[followersCollection]; ok {
		delete(recipients, followersCollection)

		if f.GetFollowers != nil {
			followers, err := f.GetFollowers(actorID)
			if err != nil {
				slog.Warn("failed to get followers", "actor", actorID, "error", err)
			} else {
				for _, follower := range followers {
					recipients[follower] = struct{}{}
				}
			}
		}
	}

	return recipients
}

// resolveInboxes converts recipient IDs to inbox URLs, deduplicating by origin.
//
// Inboxes come from the InboxStore when a fresh record exists, so a fan-out to
// N followers costs one DB query instead of N actor fetches. Only actors with
// no record, or one older than inboxMaxAge, are fetched (concurrently, bounded
// by the federation concurrency); a stale record is kept as the fallback when
// its refresh fails.
func (f *Federator) resolveInboxes(ctx context.Context, recipients map[string]struct{}) map[string]struct{} {
	var toResolve []string
	for recipientID := range recipients {
		if !IsActorID(recipientID) || IsLocalID(recipientID, f.LocalDomain) || recipientID == PublicURI {
			continue
		}
		toResolve = append(toResolve, recipientID)
	}

	known := map[string]InboxRecord{}
	if f.Inboxes != nil && len(toResolve) > 0 {
		recs, err := f.Inboxes.LookupInboxes(toResolve)
		if err != nil {
			slog.Warn("federation: inbox lookup failed; fetching actors instead", "error", err)
		} else if recs != nil {
			known = recs
		}
	}

	// Decide what to fetch before starting any goroutine: known is only read
	// here and only written again after wg.Wait, so it needs no lock.
	cutoff := time.Now().Add(-inboxMaxAge)
	var toFetch []string
	for _, id := range toResolve {
		if rec, ok := known[id]; !ok || !rec.FetchedAt.After(cutoff) {
			toFetch = append(toFetch, id)
		}
	}

	// Fetch the actors we have no fresh record for.
	var (
		mu      sync.Mutex
		fetched = make(map[string]InboxRecord) // successful refreshes
		gone    []string                       // actors that answered 410
		sem     = make(chan struct{}, f.concurrency())
		wg      sync.WaitGroup
	)
	for _, id := range toFetch {
		sem <- struct{}{}
		wg.Add(1)
		go func(id string) {
			defer func() { <-sem; wg.Done() }()

			actor, err := FetchActor(ctx, id)
			if errors.Is(err, ErrGone) {
				mu.Lock()
				gone = append(gone, id)
				mu.Unlock()
				return
			}
			if err != nil || actor == nil {
				// Keeps the stale record, if any, as the fallback.
				slog.Debug("failed to fetch actor for federation", "actor", id, "error", err)
				return
			}

			rec := InboxRecord{Inbox: actor.Inbox, FetchedAt: time.Now()}
			if actor.Endpoints != nil {
				rec.SharedInbox = actor.Endpoints.SharedInbox
			}
			mu.Lock()
			fetched[id] = rec
			mu.Unlock()
		}(id)
	}
	wg.Wait()

	for id, rec := range fetched {
		known[id] = rec
		if f.Inboxes != nil && rec.Inbox != "" {
			if err := f.Inboxes.SaveInbox(id, rec); err != nil {
				slog.Debug("federation: failed to store inbox", "actor", id, "error", err)
			}
		}
	}
	for _, id := range gone {
		// Actor was deleted: drop any stored inbox rather than keep delivering.
		delete(known, id)
		if f.Inboxes != nil {
			if err := f.Inboxes.ForgetInbox(id); err != nil {
				slog.Debug("federation: failed to forget inbox", "actor", id, "error", err)
			}
		}
	}

	inboxes := make(map[string]struct{})
	seen := make(map[string]struct{}) // origins already covered by a shared inbox
	for _, id := range toResolve {
		rec, ok := known[id]
		if !ok {
			continue
		}
		inbox := rec.Inbox
		if rec.SharedInbox != "" {
			// Use shared inbox, but only once per origin to avoid
			// delivering the same activity multiple times to one server.
			origin := extractOrigin(rec.SharedInbox)
			if _, already := seen[origin]; already {
				continue
			}
			seen[origin] = struct{}{}
			inbox = rec.SharedInbox
		}
		if inbox != "" {
			inboxes[inbox] = struct{}{}
		}
	}
	return inboxes
}

// GetActorInbox returns the inbox URL for an AP actor.
func GetActorInbox(ctx context.Context, actorID string) (string, error) {
	actor, err := FetchActor(ctx, actorID)
	if err != nil {
		return "", err
	}
	if actor.Endpoints != nil && actor.Endpoints.SharedInbox != "" {
		return actor.Endpoints.SharedInbox, nil
	}
	return actor.Inbox, nil
}

// ActivityToMap converts an Activity struct to a generic map for sending.
func ActivityToMap(v interface{}) map[string]interface{} {
	data, _ := json.Marshal(v)
	m := make(map[string]interface{})
	_ = json.Unmarshal(data, &m)
	m["@context"] = DefaultContext
	return m
}

// priorityFor returns the outbox priority for an activity type.
func (f *Federator) priorityFor(activityType string) int {
	switch activityType {
	case "Like", "EmojiReact", "Announce", "Delete", "Follow", "Undo":
		return 0 // real-time
	case "Update":
		return 2 // background
	default:
		return 1 // normal (Create, etc.)
	}
}

// extractOrigin returns the scheme+host portion of a URL, with the host
// lowercased. Lowercasing is required because hosts are case-insensitive per
// RFC 3986/4343, but our shared-inbox dedup and per-host rate limiter both
// use the origin string as a map key — without normalization, a server that
// returns "Example.com" for one actor and "example.com" for another would
// be treated as two origins, defeating dedup. Falls back to a basic string
// scan if the URL is unparseable (defensive — should never happen on valid
// AP inbox URLs).
func extractOrigin(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err == nil && u.Scheme != "" && u.Host != "" {
		return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	}
	if idx := strings.Index(rawURL, "://"); idx != -1 {
		rest := rawURL[idx+3:]
		if slash := strings.IndexByte(rest, '/'); slash != -1 {
			return strings.ToLower(rawURL[:idx+3+slash])
		}
		return strings.ToLower(rawURL)
	}
	return strings.ToLower(rawURL)
}
