package bsky

import (
	"context"
	"encoding/json"
	"errors"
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
	subject, err := p.strongRef(ctx, atURI)
	if errors.Is(err, ErrPostNotFound) {
		return nil // target was deleted, not retryable
	}
	if err != nil {
		return err
	}

	type baseRecord struct {
		Type      string `json:"$type"`
		Subject   Ref    `json:"subject"`
		CreatedAt string `json:"createdAt"`
	}
	rec := baseRecord{
		Type:      recordType,
		Subject:   subject,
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

// selfReplyWait is how long a reply to one of our own notes is held back when
// its parent is not on Bluesky yet. The notes of a thread are queued by
// separate goroutines, so a reply can be claimed before its parent; posting it
// then would detach it from the thread for good.
const selfReplyWait = 2 * time.Minute

// errParentNotBridged makes the outbox retry a self-reply whose parent has not
// been posted to Bluesky yet.
var errParentNotBridged = errors.New("bsky: reply parent not posted yet")

// strongRef resolves an AT URI to the URI+CID pair Bluesky requires wherever a
// record references a post.
func (p *Poster) strongRef(ctx context.Context, atURI string) (Ref, error) {
	post, err := p.Client.GetPost(ctx, atURI)
	if err != nil {
		return Ref{}, err
	}
	return Ref{URI: post.URI, CID: post.CID}, nil
}

// isSelfReply reports whether a reply is addressed to nobody but its own
// author, i.e. it continues the author's own thread.
func isSelfReply(event *nostr.Event) bool {
	for _, tag := range event.Tags {
		if len(tag) >= 2 && tag[0] == "p" && tag[1] != event.PubKey {
			return false
		}
	}
	return true
}

// resolveReply builds the reply block for a note. It returns nil when the note
// is not a reply or its parent is not a Bluesky post (the note is then posted
// top-level), and an error when the attempt should be retried.
//
// The root comes from the Bluesky parent record, not from the Nostr root tag:
// Bluesky needs the root of its own thread, and the Nostr root may be a note
// that was never bridged.
func (p *Poster) resolveReply(ctx context.Context, event *nostr.Event) (*Reply, error) {
	parentID := replyParentID(event)
	if parentID == "" {
		return nil, nil
	}
	parentURI, ok := p.Store.GetAPIDForObject(parentID)
	if !ok {
		if isSelfReply(event) && time.Since(event.CreatedAt.Time()) < selfReplyWait {
			return nil, errParentNotBridged
		}
		return nil, nil
	}
	if !strings.HasPrefix(parentURI, "at://") {
		return nil, nil // parent lives on the Fediverse, not on Bluesky
	}

	parent, err := p.Client.GetPost(ctx, parentURI)
	if errors.Is(err, ErrPostNotFound) {
		return nil, nil // parent was deleted
	}
	if err != nil {
		return nil, err
	}

	reply := &Reply{
		Root:   Ref{URI: parent.URI, CID: parent.CID},
		Parent: Ref{URI: parent.URI, CID: parent.CID},
	}
	if record, ok := parent.Record.(map[string]any); ok {
		if block, ok := record["reply"].(map[string]any); ok {
			if root, ok := block["root"].(map[string]any); ok {
				uri, _ := root["uri"].(string)
				cid, _ := root["cid"].(string)
				if uri != "" && cid != "" {
					reply.Root = Ref{URI: uri, CID: cid}
				}
			}
		}
	}
	return reply, nil
}

// postNote creates a Bluesky post from a Nostr kind-1 event.
func (p *Poster) postNote(ctx context.Context, event *nostr.Event) error {
	post, err := NostrNoteToFeedPost(event, p.ExternalBaseURL)
	if err != nil {
		return err
	}

	// Thread the post under its parent. Resolved before any upload so a retry
	// (parent not posted yet, network error) does not repeat the uploads.
	if post.Reply, err = p.resolveReply(ctx, event); err != nil {
		return err
	}

	// Quote post: resolve the q-tag to the quoted post's URI+CID.
	var quote *EmbedRef
	for _, tag := range event.Tags {
		if len(tag) >= 2 && tag[0] == "q" {
			if uri, ok := p.Store.GetAPIDForObject(tag[1]); ok && strings.HasPrefix(uri, "at://") {
				ref, err := p.strongRef(ctx, uri)
				switch {
				case errors.Is(err, ErrPostNotFound):
					// Quoted post was deleted: post without the embed.
				case err != nil:
					return err
				default:
					quote = &EmbedRef{URI: ref.URI, CID: ref.CID}
				}
			}
			break
		}
	}

	// Outbound images: extract NIP-94 imeta tags, download, upload as blobs.
	images := ExtractImetaTags(event, 4)
	if embed := p.uploadImages(ctx, images); embed != nil {
		post.Embed = embed
	}

	if quote != nil {
		if post.Embed != nil && post.Embed.Type == "app.bsky.embed.images" {
			post.Embed = &Embed{
				Type:   "app.bsky.embed.recordWithMedia",
				Record: &Embed{Type: "app.bsky.embed.record", Record: quote},
				Media:  post.Embed,
			}
		} else {
			post.Embed = &Embed{
				Type:   "app.bsky.embed.record",
				Record: quote,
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
