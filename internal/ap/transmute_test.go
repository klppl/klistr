package ap

import (
	"strings"
	"testing"

	"github.com/nbd-wtf/go-nostr"
)

func testTC() *TransmuteContext {
	return &TransmuteContext{
		LocalDomain:   "https://bridge.example.com",
		LocalActorURL: "https://bridge.example.com/users/alice",
		PublicKeyPem:  "test-key-pem",
		GetAPIDForObject: func(nostrID string) (string, bool) {
			return "https://bridge.example.com/objects/" + nostrID, true
		},
	}
}

// ─── ToNote ──────────────────────────────────────────────────────────────────

func TestToNote(t *testing.T) {
	t.Run("simple note", func(t *testing.T) {
		event := &nostr.Event{
			ID:        "note123",
			PubKey:    "pubkey123",
			Kind:      1,
			Content:   "Hello Fediverse!",
			CreatedAt: nostr.Timestamp(1700000000),
			Tags:      nostr.Tags{},
		}
		tc := testTC()
		note := ToNote(event, tc)

		if note.Type != "Note" {
			t.Errorf("Type = %q, want %q", note.Type, "Note")
		}
		if note.ID != "https://bridge.example.com/objects/note123" {
			t.Errorf("ID = %q, want URL with event ID", note.ID)
		}
		if note.AttributedTo != "https://bridge.example.com/users/alice" {
			t.Errorf("AttributedTo = %q, want local actor URL", note.AttributedTo)
		}
		if !strings.Contains(note.Content, "Hello Fediverse!") {
			t.Errorf("Content = %q, should contain original text", note.Content)
		}
		if note.Published == "" {
			t.Error("Published should not be empty")
		}
		if len(note.To) == 0 || note.To[0] != PublicURI {
			t.Errorf("To should include PublicURI, got %v", note.To)
		}
		if note.Generator == nil || note.Generator.Name != "klistr" {
			t.Error("Generator should be set to klistr")
		}
	})

	t.Run("note with content warning", func(t *testing.T) {
		event := &nostr.Event{
			ID:        "note456",
			PubKey:    "pubkey123",
			Kind:      1,
			Content:   "Spoiler content",
			CreatedAt: nostr.Timestamp(1700000000),
			Tags:      nostr.Tags{{"content-warning", "spoiler alert"}},
		}
		tc := testTC()
		note := ToNote(event, tc)

		if !note.Sensitive {
			t.Error("Sensitive should be true")
		}
		if note.Summary != "spoiler alert" {
			t.Errorf("Summary = %q, want %q", note.Summary, "spoiler alert")
		}
	})

	t.Run("note with imeta image attachment", func(t *testing.T) {
		event := &nostr.Event{
			ID:        "note789",
			PubKey:    "pubkey123",
			Kind:      1,
			Content:   "Check this image",
			CreatedAt: nostr.Timestamp(1700000000),
			Tags: nostr.Tags{
				{"imeta", "url https://cdn.example.com/photo.jpg", "m image/jpeg", "dim 800x600", "alt A nice photo"},
			},
		}
		tc := testTC()
		note := ToNote(event, tc)

		if len(note.Attachment) != 1 {
			t.Fatalf("Attachment count = %d, want 1", len(note.Attachment))
		}
		att := note.Attachment[0]
		if att.URL != "https://cdn.example.com/photo.jpg" {
			t.Errorf("Attachment URL = %q", att.URL)
		}
		if att.MediaType != "image/jpeg" {
			t.Errorf("MediaType = %q", att.MediaType)
		}
		if att.Type != "Image" {
			t.Errorf("Type = %q, want %q", att.Type, "Image")
		}
		if att.Width != 800 || att.Height != 600 {
			t.Errorf("Dimensions = %dx%d, want 800x600", att.Width, att.Height)
		}
		if att.Name != "A nice photo" {
			t.Errorf("Name (alt) = %q, want %q", att.Name, "A nice photo")
		}
	})

	t.Run("note with p-tag mention", func(t *testing.T) {
		event := &nostr.Event{
			ID:        "noteABC",
			PubKey:    "pubkey123",
			Kind:      1,
			Content:   "Hey @someone",
			CreatedAt: nostr.Timestamp(1700000000),
			Tags:      nostr.Tags{{"p", "mentionedpubkey1234567890abcdef"}},
		}
		tc := testTC()
		note := ToNote(event, tc)

		// A p-tagged pubkey with no known Fediverse actor is a plain Nostr
		// user: it must not turn into a Mention (it used to become a mention of
		// the local actor itself). Resolvable pubkeys are covered by
		// TestToNoteAddressesMentionedFediverseActor.
		for _, tag := range note.Tag {
			if m, ok := tag.(Mention); ok {
				t.Errorf("unexpected Mention %+v for an unknown pubkey", m)
			}
		}
		if len(note.To) != 1 || note.To[0] != PublicURI {
			t.Errorf("To = %v, want only the public collection", note.To)
		}
	})
}

// ─── ToActor ─────────────────────────────────────────────────────────────────

func TestToActor(t *testing.T) {
	t.Run("kind-0 with full metadata", func(t *testing.T) {
		meta := `{"name":"Alice","about":"A Nostr user","picture":"https://example.com/avatar.jpg","banner":"https://example.com/banner.jpg"}`
		event := &nostr.Event{
			ID:        "meta123",
			PubKey:    "pubkey123",
			Kind:      0,
			Content:   meta,
			CreatedAt: nostr.Timestamp(1700000000),
			Tags:      nostr.Tags{},
		}
		tc := testTC()
		actor := ToActor(event, tc)

		if actor.ID != "https://bridge.example.com/users/alice" {
			t.Errorf("ID = %q", actor.ID)
		}
		if actor.Type != "Person" {
			t.Errorf("Type = %q, want %q", actor.Type, "Person")
		}
		if actor.Name != "Alice" {
			t.Errorf("Name = %q, want %q", actor.Name, "Alice")
		}
		if !strings.Contains(actor.Summary, "A Nostr user") {
			t.Errorf("Summary = %q, should contain 'A Nostr user'", actor.Summary)
		}
		if actor.PreferredUsername != "pubkey123" {
			t.Errorf("PreferredUsername = %q, want %q", actor.PreferredUsername, "pubkey123")
		}
		if actor.Inbox != "https://bridge.example.com/users/alice/inbox" {
			t.Errorf("Inbox = %q", actor.Inbox)
		}
		if actor.Outbox != "https://bridge.example.com/users/alice/outbox" {
			t.Errorf("Outbox = %q", actor.Outbox)
		}
		if actor.Followers != "https://bridge.example.com/users/alice/followers" {
			t.Errorf("Followers = %q", actor.Followers)
		}
		if actor.Following != "https://bridge.example.com/users/alice/following" {
			t.Errorf("Following = %q", actor.Following)
		}

		// PublicKey
		if actor.PublicKey == nil {
			t.Fatal("PublicKey should not be nil")
		}
		if actor.PublicKey.PublicKeyPem != "test-key-pem" {
			t.Errorf("PublicKeyPem = %q", actor.PublicKey.PublicKeyPem)
		}
		if actor.PublicKey.Owner != "https://bridge.example.com/users/alice" {
			t.Errorf("PublicKey.Owner = %q", actor.PublicKey.Owner)
		}

		// Icon (profile picture)
		if actor.Icon == nil {
			t.Fatal("Icon should not be nil")
		}
		if actor.Icon.URL != "https://example.com/avatar.jpg" {
			t.Errorf("Icon.URL = %q", actor.Icon.URL)
		}

		// Image (banner)
		if actor.Image == nil {
			t.Fatal("Image should not be nil")
		}
		if actor.Image.URL != "https://example.com/banner.jpg" {
			t.Errorf("Image.URL = %q", actor.Image.URL)
		}

		// Endpoints
		if actor.Endpoints == nil {
			t.Fatal("Endpoints should not be nil")
		}
		if actor.Endpoints.SharedInbox != "https://bridge.example.com/inbox" {
			t.Errorf("SharedInbox = %q", actor.Endpoints.SharedInbox)
		}

		// ProxyOf
		if len(actor.ProxyOf) != 1 {
			t.Fatalf("ProxyOf count = %d, want 1", len(actor.ProxyOf))
		}
		if actor.ProxyOf[0].Protocol != NostrProtocolURI {
			t.Errorf("ProxyOf protocol = %q", actor.ProxyOf[0].Protocol)
		}
	})

	t.Run("kind-0 without picture and banner", func(t *testing.T) {
		meta := `{"name":"Bob","about":"Minimal profile"}`
		event := &nostr.Event{
			ID:        "meta456",
			PubKey:    "pubkey456",
			Kind:      0,
			Content:   meta,
			CreatedAt: nostr.Timestamp(1700000000),
			Tags:      nostr.Tags{},
		}
		tc := testTC()
		actor := ToActor(event, tc)

		if actor.Icon != nil {
			t.Error("Icon should be nil when no picture")
		}
		if actor.Image != nil {
			t.Error("Image should be nil when no banner")
		}
	})
}

// ─── Addressing and IDs ──────────────────────────────────────────────────────

const (
	testLocalPubkey = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testBobPubkey   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	testNostrPubkey = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	testBobActor    = "https://mastodon.example/users/bob"
)

// addressingTC knows one bridged Fediverse actor (bob) and one remote object.
func addressingTC() *TransmuteContext {
	tc := testTC()
	tc.GetAPIDForObject = func(nostrID string) (string, bool) {
		switch nostrID {
		case "bobnote":
			return "https://mastodon.example/users/bob/statuses/1", true
		case "mirrored":
			// One of our own notes that was mirrored to Bluesky.
			return "at://did:plc:me/app.bsky.feed.post/abc", true
		}
		return "", false
	}
	tc.GetActorForKey = func(pubkey string) (string, bool) {
		if pubkey == testBobPubkey {
			return testBobActor, true
		}
		return "", false
	}
	return tc
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// A reply to a Fediverse user must be addressed to that user and mention them,
// or their server never receives it unless they happen to follow us.
func TestToNoteAddressesMentionedFediverseActor(t *testing.T) {
	tc := addressingTC()
	event := &nostr.Event{
		ID: "reply1", PubKey: testLocalPubkey, Kind: 1, Content: "hi bob",
		Tags: nostr.Tags{
			{"e", "bobnote", "", "root"},
			{"p", testBobPubkey},
			{"p", testNostrPubkey}, // plain Nostr user: no Fediverse actor
			{"p", testLocalPubkey},
		},
	}
	note := ToNote(event, tc)

	if !containsString(note.To, testBobActor) {
		t.Errorf("To = %v, want it to include %s", note.To, testBobActor)
	}
	if note.InReplyTo != "https://mastodon.example/users/bob/statuses/1" {
		t.Errorf("InReplyTo = %q", note.InReplyTo)
	}
	var mentions []Mention
	for _, tag := range note.Tag {
		if m, ok := tag.(Mention); ok {
			mentions = append(mentions, m)
		}
	}
	if len(mentions) != 1 || mentions[0].Href != testBobActor {
		t.Errorf("mentions = %+v, want exactly one for %s", mentions, testBobActor)
	}
}

func TestReactionsAndBoostsAddressTheAuthor(t *testing.T) {
	tc := addressingTC()
	tags := nostr.Tags{{"e", "bobnote"}, {"p", testBobPubkey}}

	like := ToLike(&nostr.Event{ID: "like1", PubKey: testLocalPubkey, Kind: 7, Content: "+", Tags: tags}, tc)
	if !containsString(like.To, testBobActor) {
		t.Errorf("Like To = %v, want it to include %s", like.To, testBobActor)
	}

	react := ToEmojiReact(&nostr.Event{ID: "react1", PubKey: testLocalPubkey, Kind: 7, Content: "🔥", Tags: tags}, tc)
	if to, _ := react["to"].([]string); !containsString(to, testBobActor) {
		t.Errorf("EmojiReact to = %v, want it to include %s", react["to"], testBobActor)
	}

	boost := ToAnnounce(&nostr.Event{ID: "boost1", PubKey: testLocalPubkey, Kind: 6, Tags: tags}, tc)
	if !containsString(boost.To, testBobActor) {
		t.Errorf("Announce To = %v, want it to include %s", boost.To, testBobActor)
	}
}

// A note mirrored to Bluesky maps to an at:// URI. That must never leak into
// ActivityPub: a reply to it has to point at our own object URL, and deleting
// it has to delete our own object.
func TestObjectURLIgnoresBlueskyMappings(t *testing.T) {
	tc := addressingTC()
	const want = "https://bridge.example.com/objects/mirrored"

	note := ToNote(&nostr.Event{
		ID: "thread2", PubKey: testLocalPubkey, Kind: 1, Content: "2/2",
		Tags: nostr.Tags{{"e", "mirrored", "", "root"}},
	}, tc)
	if note.InReplyTo != want {
		t.Errorf("InReplyTo = %q, want %q", note.InReplyTo, want)
	}

	del := ToDelete(&nostr.Event{
		ID: "del1", PubKey: testLocalPubkey, Kind: 5, Tags: nostr.Tags{{"e", "mirrored"}},
	}, tc)
	if del.Object != want {
		t.Errorf("Delete object = %v, want %q", del.Object, want)
	}
}

// Activities built in the same second must not share an ID: the outbox drops a
// second activity with the same ID bound for the same (shared) inbox.
func TestActivityIDsAreUnique(t *testing.T) {
	local := "https://bridge.example.com/users/alice"
	a, b := "https://mastodon.example/users/a", "https://mastodon.example/users/b"
	follow := map[string]any{"id": "x", "type": "Follow"}
	tc := testTC()

	pairs := map[string][2]map[string]any{
		"Follow":       {BuildFollow(local, a), BuildFollow(local, b)},
		"Follow again": {BuildFollow(local, a), BuildFollow(local, a)},
		"Undo Follow":  {BuildUndoFollow(local, a), BuildUndoFollow(local, b)},
		"Accept":       {BuildAccept(follow, local, a), BuildAccept(follow, local, b)},
		"Reject":       {BuildReject(follow, local, a), BuildReject(follow, local, b)},
		"Block again":  {ToBlock(a, tc), ToBlock(a, tc)},
		"Undo Block":   {BuildUndoBlock(a, tc), BuildUndoBlock(a, tc)},
	}
	for name, pair := range pairs {
		if pair[0]["id"] == pair[1]["id"] {
			t.Errorf("%s: both activities have id %v", name, pair[0]["id"])
		}
	}
}
