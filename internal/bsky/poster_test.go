package bsky

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nbd-wtf/go-nostr"
)

// memStore is an in-memory object mapping for poster and poller tests.
type memStore struct {
	mu      sync.Mutex
	byNostr map[string]string // nostr ID → AT URI / AP ID
	byAP    map[string]string
	kv      map[string]string
}

func newMemStore() *memStore {
	return &memStore{byNostr: map[string]string{}, byAP: map[string]string{}, kv: map[string]string{}}
}

func (s *memStore) AddObject(apID, nostrID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byNostr[nostrID] = apID
	s.byAP[apID] = nostrID
	return nil
}

func (s *memStore) DeleteObject(apID, nostrID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byNostr, nostrID)
	delete(s.byAP, apID)
	return nil
}

func (s *memStore) GetAPIDForObject(nostrID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.byNostr[nostrID]
	return v, ok
}

func (s *memStore) GetNostrIDForObject(apID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.byAP[apID]
	return v, ok
}

func (s *memStore) AddFollow(string, string) error { return nil }

func (s *memStore) SetKV(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kv[key] = value
	return nil
}

func (s *memStore) GetKV(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.kv[key]
	return v, ok
}

// fakePDS serves app.bsky.feed.getPosts from a fixed set of posts and records
// every createRecord body.
type fakePDS struct {
	posts   map[string]map[string]any // AT URI → post view
	mu      sync.Mutex
	created []map[string]any
	n       atomic.Int32
}

func (f *fakePDS) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/xrpc/app.bsky.feed.getPosts":
			var out []map[string]any
			for _, uri := range r.URL.Query()["uris"] {
				if p, ok := f.posts[uri]; ok {
					out = append(out, p)
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"posts": out})
		case "/xrpc/com.atproto.repo.createRecord":
			var req map[string]any
			json.NewDecoder(r.Body).Decode(&req)
			f.mu.Lock()
			f.created = append(f.created, req)
			f.mu.Unlock()
			n := f.n.Add(1)
			json.NewEncoder(w).Encode(map[string]any{
				"uri": "at://did:plc:me/" + req["collection"].(string) + "/new" + string(rune('0'+n)),
				"cid": "cidnew",
			})
		default:
			http.NotFound(w, r)
		}
	})
}

func (f *fakePDS) lastRecord(t *testing.T) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.created) == 0 {
		t.Fatal("no record was created")
	}
	rec, _ := f.created[len(f.created)-1]["record"].(map[string]any)
	return rec
}

func newTestPoster(t *testing.T, pds *fakePDS) (*Poster, *memStore) {
	t.Helper()
	srv := httptest.NewServer(pds.handler())
	t.Cleanup(srv.Close)
	client := NewClient("me.test", "pw")
	client.PDSURL = srv.URL
	client.session = &Session{DID: "did:plc:me", Handle: "me.test", AccessJwt: "jwt"}
	store := newMemStore()
	return &Poster{Client: client, Store: store, ExternalBaseURL: "https://njump.me"}, store
}

func postView(uri, cid string, record map[string]any) map[string]any {
	if record == nil {
		record = map[string]any{"text": "hi"}
	}
	return map[string]any{"uri": uri, "cid": cid, "record": record}
}

const (
	me    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	other = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func refOf(t *testing.T, v any) (uri, cid string) {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("expected a ref object, got %#v", v)
	}
	uri, _ = m["uri"].(string)
	cid, _ = m["cid"].(string)
	return
}

// A reply must carry both the URI and the CID of its parent and root: Bluesky
// rejects a strongRef without a CID, so the reply would never be posted.
func TestPostNoteReplyCarriesCIDs(t *testing.T) {
	pds := &fakePDS{posts: map[string]map[string]any{
		"at://did:plc:me/app.bsky.feed.post/parent": postView("at://did:plc:me/app.bsky.feed.post/parent", "cidparent", nil),
	}}
	p, store := newTestPoster(t, pds)
	store.AddObject("at://did:plc:me/app.bsky.feed.post/parent", "parentnostr")

	event := &nostr.Event{
		ID: "replynostr", PubKey: me, Kind: 1, Content: "a reply", CreatedAt: nostr.Now(),
		Tags: nostr.Tags{{"e", "parentnostr", "", "root"}},
	}
	if err := p.HandleDirect(context.Background(), event); err != nil {
		t.Fatal(err)
	}

	reply, ok := pds.lastRecord(t)["reply"].(map[string]any)
	if !ok {
		t.Fatal("post has no reply block")
	}
	for _, key := range []string{"root", "parent"} {
		uri, cid := refOf(t, reply[key])
		if uri != "at://did:plc:me/app.bsky.feed.post/parent" || cid != "cidparent" {
			t.Errorf("%s = (%q, %q), want the parent's URI and CID", key, uri, cid)
		}
	}
}

// The thread root comes from the Bluesky parent, not from the Nostr root tag:
// the Nostr root may never have been bridged while the parent was.
func TestPostNoteReplyTakesRootFromParent(t *testing.T) {
	parent := "at://did:plc:them/app.bsky.feed.post/parent"
	pds := &fakePDS{posts: map[string]map[string]any{
		parent: postView(parent, "cidparent", map[string]any{
			"text": "their reply",
			"reply": map[string]any{
				"root":   map[string]any{"uri": "at://did:plc:me/app.bsky.feed.post/root", "cid": "cidroot"},
				"parent": map[string]any{"uri": "at://did:plc:me/app.bsky.feed.post/root", "cid": "cidroot"},
			},
		}),
	}}
	p, store := newTestPoster(t, pds)
	store.AddObject(parent, "parentnostr")

	event := &nostr.Event{
		ID: "replynostr", PubKey: me, Kind: 1, Content: "back at you", CreatedAt: nostr.Now(),
		Tags: nostr.Tags{
			{"e", "unbridgedroot", "", "root"},
			{"e", "parentnostr", "", "reply"},
			{"p", other},
		},
	}
	if err := p.HandleDirect(context.Background(), event); err != nil {
		t.Fatal(err)
	}

	reply, ok := pds.lastRecord(t)["reply"].(map[string]any)
	if !ok {
		t.Fatal("post has no reply block")
	}
	if uri, cid := refOf(t, reply["root"]); uri != "at://did:plc:me/app.bsky.feed.post/root" || cid != "cidroot" {
		t.Errorf("root = (%q, %q), want the Bluesky thread root", uri, cid)
	}
	if uri, cid := refOf(t, reply["parent"]); uri != parent || cid != "cidparent" {
		t.Errorf("parent = (%q, %q)", uri, cid)
	}
}

// Notes of a self-thread reach the queue in no fixed order. A reply to our own
// note whose parent is not on Bluesky yet must be retried, not posted detached.
func TestPostNoteSelfReplyWaitsForParent(t *testing.T) {
	pds := &fakePDS{}
	p, _ := newTestPoster(t, pds)

	event := &nostr.Event{
		ID: "second", PubKey: me, Kind: 1, Content: "2/2", CreatedAt: nostr.Now(),
		Tags: nostr.Tags{{"e", "first", "", "root"}, {"p", me}},
	}
	err := p.HandleDirect(context.Background(), event)
	if !errors.Is(err, errParentNotBridged) {
		t.Fatalf("err = %v, want errParentNotBridged", err)
	}
	if len(pds.created) != 0 {
		t.Fatal("reply was posted before its parent")
	}

	// Once the note is old enough the parent is not coming: post it anyway.
	event.CreatedAt = nostr.Timestamp(time.Now().Add(-2 * selfReplyWait).Unix())
	if err := p.HandleDirect(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	if _, threaded := pds.lastRecord(t)["reply"]; threaded {
		t.Error("expected a top-level post when the parent never arrives")
	}
}

// A reply to someone else's unbridged Nostr note is posted right away.
func TestPostNoteReplyToUnbridgedNoteIsNotDelayed(t *testing.T) {
	pds := &fakePDS{}
	p, _ := newTestPoster(t, pds)

	event := &nostr.Event{
		ID: "reply", PubKey: me, Kind: 1, Content: "hello", CreatedAt: nostr.Now(),
		Tags: nostr.Tags{{"e", "theirs", "", "root"}, {"p", other}},
	}
	if err := p.HandleDirect(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	if len(pds.created) != 1 {
		t.Fatalf("created %d records, want 1", len(pds.created))
	}
}

// Likes and reposts reference their subject with a strongRef too.
func TestLikeAndRepostCarrySubjectCID(t *testing.T) {
	target := "at://did:plc:them/app.bsky.feed.post/target"
	for _, kind := range []int{6, 7} {
		pds := &fakePDS{posts: map[string]map[string]any{target: postView(target, "cidtarget", nil)}}
		p, store := newTestPoster(t, pds)
		store.AddObject(target, "targetnostr")

		event := &nostr.Event{
			ID: "reaction", PubKey: me, Kind: kind, Content: "", CreatedAt: nostr.Now(),
			Tags: nostr.Tags{{"e", "targetnostr"}},
		}
		if kind == 7 {
			event.Content = "+"
		}
		if err := p.HandleDirect(context.Background(), event); err != nil {
			t.Fatal(err)
		}
		if uri, cid := refOf(t, pds.lastRecord(t)["subject"]); uri != target || cid != "cidtarget" {
			t.Errorf("kind %d subject = (%q, %q), want the target's URI and CID", kind, uri, cid)
		}
	}
}

// Quote posts embed the quoted record by strongRef.
func TestQuotePostCarriesCID(t *testing.T) {
	target := "at://did:plc:them/app.bsky.feed.post/target"
	pds := &fakePDS{posts: map[string]map[string]any{target: postView(target, "cidtarget", nil)}}
	p, store := newTestPoster(t, pds)
	store.AddObject(target, "targetnostr")

	event := &nostr.Event{
		ID: "quote", PubKey: me, Kind: 1, Content: "look at this", CreatedAt: nostr.Now(),
		Tags: nostr.Tags{{"q", "targetnostr"}},
	}
	if err := p.HandleDirect(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	embed, _ := pds.lastRecord(t)["embed"].(map[string]any)
	if uri, cid := refOf(t, embed["record"]); uri != target || cid != "cidtarget" {
		t.Errorf("embed record = (%q, %q), want the quoted post's URI and CID", uri, cid)
	}
}
