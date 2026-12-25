package ap

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/nbd-wtf/go-nostr"
)

const (
	hLocalDomain = "https://bridge.example.com"
	hLocalActor  = "https://bridge.example.com/users/alice"
	hCarolActor  = "https://mastodon.example/users/carol"
)

// hSigner stamps events with a recognisable pubkey instead of signing them.
type hSigner struct{}

func (hSigner) SignAsUser(e *nostr.Event) error {
	e.PubKey = "local"
	e.ID = e.GetID()
	return nil
}

func (hSigner) Sign(e *nostr.Event, apID string) error {
	e.PubKey = "derived:" + apID
	e.ID = e.GetID()
	return nil
}

func (hSigner) PublicKey(apID string) (string, error) { return "derived:" + apID, nil }
func (hSigner) LocalPublicKey() string                { return "local" }
func (hSigner) CreateDMToSelf(string) (*nostr.Event, error) {
	return &nostr.Event{Kind: 4}, nil
}

type hPublisher struct {
	mu     sync.Mutex
	events []*nostr.Event
}

func (p *hPublisher) Publish(_ context.Context, e *nostr.Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, e)
	return nil
}

func (p *hPublisher) only(t *testing.T, kind int) *nostr.Event {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	var found []*nostr.Event
	for _, e := range p.events {
		if e.Kind == kind {
			found = append(found, e)
		}
	}
	if len(found) != 1 {
		t.Fatalf("published %d kind-%d events, want 1", len(found), kind)
	}
	return found[0]
}

type hStore struct {
	mu        sync.Mutex
	objects   map[string]string // AP ID → Nostr ID
	actorKeys map[string]string // pubkey → actor URL
}

func newHStore() *hStore {
	return &hStore{objects: map[string]string{}, actorKeys: map[string]string{}}
}

func (s *hStore) AddObject(apID, nostrID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[apID] = nostrID
	return nil
}
func (s *hStore) DeleteObject(apID, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, apID)
	return nil
}
func (s *hStore) AddFollow(string, string) error    { return nil }
func (s *hStore) RemoveFollow(string, string) error { return nil }
func (s *hStore) GetNostrIDForObject(apID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.objects[apID]
	return id, ok
}
func (s *hStore) GetAPFollowing(string) ([]string, error) { return nil, nil }
func (s *hStore) StoreActorKey(pubkey, actorURL string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.actorKeys[pubkey] = actorURL
	return nil
}

func newTestHandler() (*Handler, *hPublisher, *hStore) {
	pub, store := &hPublisher{}, newHStore()
	return &Handler{
		LocalDomain:    hLocalDomain,
		LocalActorURL:  hLocalActor,
		Signer:         hSigner{},
		Publisher:      pub,
		Store:          store,
		ShowSourceLink: &atomic.Bool{},
	}, pub, store
}

func hTag(e *nostr.Event, name string) string {
	for _, tag := range e.Tags {
		if len(tag) >= 2 && tag[0] == name {
			return tag[1]
		}
	}
	return ""
}

func publicActivity(id, typ, actor, object string) IncomingActivity {
	raw, _ := json.Marshal(object)
	return IncomingActivity{ID: id, Type: typ, Actor: actor, Object: raw, To: StringOrArray{PublicURI}}
}

// Our own notes are not in the objects table: their Nostr ID is in the URL.
// A like of one must still reach Nostr, and p-tag us so clients notify.
func TestLikeOfLocalNoteIsBridged(t *testing.T) {
	h, pub, _ := newTestHandler()
	like := publicActivity("https://mastodon.example/likes/1", "Like", hCarolActor, hLocalDomain+"/objects/mynote")

	if err := h.handleLike(context.Background(), like); err != nil {
		t.Fatal(err)
	}
	e := pub.only(t, 7)
	if got := hTag(e, "e"); got != "mynote" {
		t.Errorf("e-tag = %q, want mynote", got)
	}
	if got := hTag(e, "p"); got != "local" {
		t.Errorf("p-tag = %q, want the local pubkey", got)
	}
	if e.PubKey != "derived:"+hCarolActor {
		t.Errorf("signed by %q", e.PubKey)
	}
}

func TestBoostOfLocalNoteIsBridged(t *testing.T) {
	h, pub, _ := newTestHandler()
	boost := publicActivity("https://mastodon.example/boosts/1", "Announce", hCarolActor, hLocalDomain+"/objects/mynote")

	if err := h.handleAnnounce(context.Background(), boost); err != nil {
		t.Fatal(err)
	}
	e := pub.only(t, 6)
	if got := hTag(e, "e"); got != "mynote" {
		t.Errorf("e-tag = %q, want mynote", got)
	}
	if got := hTag(e, "p"); got != "local" {
		t.Errorf("p-tag = %q, want the local pubkey", got)
	}
}

// A mention of the local actor must p-tag the user's real pubkey, not a key
// derived from the actor URL (which nobody is listening for).
func TestMentionOfLocalActorTagsRealPubkey(t *testing.T) {
	h, _, _ := newTestHandler()
	note := &Note{
		ID:           "https://mastodon.example/users/carol/statuses/9",
		AttributedTo: hCarolActor,
		Content:      "<p>hey @alice</p>",
		Tag: []any{
			map[string]any{"type": "Mention", "href": hLocalActor, "name": "@alice@bridge.example.com"},
		},
	}
	event, err := h.noteToEvent(context.Background(), note)
	if err != nil || event == nil {
		t.Fatalf("noteToEvent = %v, %v", event, err)
	}
	if got := hTag(event, "p"); got != "local" {
		t.Errorf("p-tag = %q, want the local pubkey", got)
	}
}

// Signing for a remote actor records which actor the derived key belongs to,
// so a later reply or like from Nostr can be addressed to them.
func TestSigningRemembersActorKey(t *testing.T) {
	h, _, store := newTestHandler()
	if err := h.signEvent(&nostr.Event{Kind: 1}, hCarolActor); err != nil {
		t.Fatal(err)
	}
	if got := store.actorKeys["derived:"+hCarolActor]; got != hCarolActor {
		t.Errorf("actor key = %q, want %q", got, hCarolActor)
	}
}
