package bsky

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/nbd-wtf/go-nostr"
)

// PosterStore is the subset of db.Store used by the Poster.
type PosterStore interface {
	AddObject(apID, nostrID string) error
	DeleteObject(apID, nostrID string) error
	GetAPIDForObject(nostrID string) (string, bool)
	GetNostrIDForObject(apID string) (string, bool)
}

// PosterEnqueuer is an optional interface for persisting outbound Bluesky
// deliveries via the outbox queue.
type PosterEnqueuer interface {
	EnqueueBsky(destURL, payload string, priority int, sourceEventID string) error
}

// Poster handles outbound bridging from Nostr events to Bluesky records.
type Poster struct {
	Client          *Client
	Store           PosterStore
	LocalDomain     string
	ExternalBaseURL string
	// Enqueuer routes Bluesky posts through the outbox queue. Required.
	Enqueuer PosterEnqueuer
}

// Handle queues a Nostr event for mirroring to Bluesky. Called from
// nostr.Handler; runs in a goroutine. The outbox worker later calls
// HandleDirect to perform the XRPC calls.
func (p *Poster) Handle(ctx context.Context, event *nostr.Event) {
	if p.Enqueuer == nil {
		slog.Warn("bsky: no outbox enqueuer configured; event not mirrored", "id", event.ID)
		return
	}
	if _, exists := p.Store.GetAPIDForObject(event.ID); exists {
		return
	}
	type bskyPayload struct {
		Kind    int          `json:"kind"`
		EventID string       `json:"event_id"`
		Event   *nostr.Event `json:"event"`
	}
	payload, err := json.Marshal(bskyPayload{
		Kind:    event.Kind,
		EventID: event.ID,
		Event:   event,
	})
	if err != nil {
		slog.Warn("bsky: failed to marshal event for outbox", "id", event.ID, "error", err)
		return
	}
	priority := 1
	switch event.Kind {
	case 7, 6, 5, 9735:
		priority = 0
	}
	if err := p.Enqueuer.EnqueueBsky(p.Client.PDSURL, string(payload), priority, event.ID); err != nil {
		slog.Warn("bsky: failed to enqueue", "id", event.ID, "error", err)
	}
}

// HandleDirect performs the Bluesky XRPC calls for a Nostr event. Called by
// the outbox worker. Returns an error if the primary delivery action fails, so
// the outbox can retry.
func (p *Poster) HandleDirect(ctx context.Context, event *nostr.Event) error {
	switch event.Kind {
	case 1:
		if _, exists := p.Store.GetAPIDForObject(event.ID); exists {
			return nil // already bridged, not an error
		}
		return p.postNote(ctx, event)
	case 5:
		return p.deleteBridged(ctx, event)
	case 6:
		return p.resolveAndCreateLikeOrRepost(ctx, event, "app.bsky.feed.repost", repostType)
	case 7:
		// Only bridge "+" reactions (not emoji reactions).
		if event.Content != "+" && event.Content != "" {
			return nil
		}
		return p.resolveAndCreateLikeOrRepost(ctx, event, "app.bsky.feed.like", likeType)
	case 9735:
		// Zap receipts are bridged as likes.
		return p.resolveAndCreateLikeOrRepost(ctx, event, "app.bsky.feed.like", likeType)
	}
	return nil
}

// deleteBridged handles kind-5: it deletes bridged posts and returns the first
// error encountered so the outbox can retry. The object mapping is removed only
// after a successful DeleteRecord, so a retried attempt finds the same URI and
// re-issues the delete.
func (p *Poster) deleteBridged(ctx context.Context, event *nostr.Event) error {
	var firstErr error
	for _, tag := range event.Tags {
		if len(tag) < 2 || tag[0] != "e" {
			continue
		}
		deletedID := tag[1]
		atURI, ok := p.Store.GetAPIDForObject(deletedID)
		if !ok {
			continue
		}
		// Only delete if it looks like a Bluesky AT URI we created.
		if !strings.HasPrefix(atURI, "at://") {
			continue
		}
		collection := CollectionFromURI(atURI)
		rkey := RKeyFromURI(atURI)
		if collection == "" || rkey == "" {
			continue
		}
		slog.Info("bsky: deleting bridged post", "nostr_id", deletedID, "at_uri", atURI)
		if err := p.Client.DeleteRecord(ctx, p.Client.DID(), collection, rkey); err != nil {
			slog.Warn("bsky: delete record failed", "at_uri", atURI, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		// Evict the mapping so the idempotency guard (GetAPIDForObject) no
		// longer blocks a potential re-post of the same Nostr event ID, and
		// so a retry doesn't re-issue an already-successful delete.
		if err := p.Store.DeleteObject(atURI, deletedID); err != nil {
			slog.Warn("bsky: failed to remove object mapping", "at_uri", atURI, "error", err)
		}
	}
	return firstErr
}

// resolveAndCreateLikeOrRepost resolves a target Nostr event ID from e-tags to an
// AT URI and creates a Bluesky repo record (repost or like).
// Returns nil on success or on non-retryable skips (already bridged, no target, not bridged).
func (p *Poster) resolveAndCreateLikeOrRepost(ctx context.Context, event *nostr.Event, collection, recordType string) error {
	if _, exists := p.Store.GetAPIDForObject(event.ID); exists {
		return nil
	}

	var targetNostrID string
	for _, tag := range event.Tags {
		if len(tag) >= 2 && tag[0] == "e" {
			targetNostrID = tag[1]
			break
		}
	}
	if targetNostrID == "" {
		return nil
	}

	atURI, ok := p.Store.GetAPIDForObject(targetNostrID)
	if !ok || !strings.HasPrefix(atURI, "at://") {
		return nil // target not bridged, not retryable
	}

	type baseRecord struct {
		Type      string `json:"$type"`
		Subject   Ref    `json:"subject"`
		CreatedAt string `json:"createdAt"`
	}
	rec := baseRecord{
		Type:      recordType,
		Subject:   Ref{URI: atURI},
		CreatedAt: event.CreatedAt.Time().UTC().Format(time.RFC3339),
	}

	resp, err := p.Client.CreateRecord(ctx, CreateRecordRequest{
		Repo:       p.Client.DID(),
		Collection: collection,
		Record:     rec,
	})
	if err != nil {
		return err
	}

	slog.Info("bsky: created record", "nostr_id", event.ID, "at_uri", resp.URI)
	p.Store.AddObject(resp.URI, event.ID)
	return nil
}

// postNote creates a Bluesky post from a Nostr kind-1 event.
func (p *Poster) postNote(ctx context.Context, event *nostr.Event) error {
	getATURI := func(nostrID string) (string, bool) {
		return p.Store.GetAPIDForObject(nostrID)
	}

	post, err := NostrNoteToFeedPost(event, p.ExternalBaseURL, getATURI)
	if err != nil {
		return err
	}

	// Outbound images: extract NIP-94 imeta tags, download, upload as blobs.
	images := ExtractImetaTags(event, 4)
	if embed := p.uploadImages(ctx, images); embed != nil {
		post.Embed = embed
	}

	// Quote post: detect q-tag and build embed.record (or recordWithMedia).
	var quoteATURI string
	for _, tag := range event.Tags {
		if len(tag) >= 2 && tag[0] == "q" {
			if uri, ok := getATURI(tag[1]); ok && strings.HasPrefix(uri, "at://") {
				quoteATURI = uri
			}
			break
		}
	}
	if quoteATURI != "" {
		if post.Embed != nil && post.Embed.Type == "app.bsky.embed.images" {
			post.Embed = &Embed{
				Type:   "app.bsky.embed.recordWithMedia",
				Record: &EmbedRef{URI: quoteATURI},
				Media:  post.Embed,
			}
		} else {
			post.Embed = &Embed{
				Type:   "app.bsky.embed.record",
				Record: &EmbedRef{URI: quoteATURI},
			}
		}
	}

	// Content warning: map NIP-36 content-warning tag to Bluesky self-labels.
	if labels := BuildSelfLabels(event); labels != nil {
		post.Labels = labels
	}

	resp, err := p.Client.CreateRecord(ctx, CreateRecordRequest{
		Repo:       p.Client.DID(),
		Collection: "app.bsky.feed.post",
		Record:     post,
	})
	if err != nil {
		return err
	}

	slog.Info("bsky: posted note", "nostr_id", event.ID, "at_uri", resp.URI)
	return p.Store.AddObject(resp.URI, event.ID)
}

// uploadImages downloads image URLs and uploads them as Bluesky blobs.
func (p *Poster) uploadImages(ctx context.Context, images []imetaInfo) *Embed {
	if len(images) == 0 {
		return nil
	}
	var embedImages []EmbedImage
	httpClient := &http.Client{Timeout: 10 * time.Second}
	for _, img := range images {
		resp, err := httpClient.Get(img.URL)
		if err != nil {
			slog.Debug("bsky: failed to download image", "url", img.URL, "error", err)
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1_000_000))
		resp.Body.Close()
		if err != nil {
			continue
		}
		mimeType := img.MimeType
		if mimeType == "" {
			mimeType = resp.Header.Get("Content-Type")
		}
		if mimeType == "" {
			mimeType = "image/jpeg"
		}
		blob, err := p.Client.UploadBlob(ctx, data, mimeType)
		if err != nil {
			slog.Warn("bsky: failed to upload blob", "url", img.URL, "error", err)
			continue
		}
		ei := EmbedImage{Alt: img.Alt, Image: *blob}
		if img.Width > 0 && img.Height > 0 {
			ei.AspectRatio = &AspectRatio{Width: img.Width, Height: img.Height}
		}
		embedImages = append(embedImages, ei)
	}
	if len(embedImages) == 0 {
		return nil
	}
	return &Embed{Type: "app.bsky.embed.images", Images: embedImages}
}
