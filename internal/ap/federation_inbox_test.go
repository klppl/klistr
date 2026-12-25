package ap

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memInboxStore struct {
	mu   sync.Mutex
	recs map[string]InboxRecord
}

func (m *memInboxStore) LookupInboxes(actorURLs []string) (map[string]InboxRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]InboxRecord{}
	for _, u := range actorURLs {
		if r, ok := m.recs[u]; ok {
			out[u] = r
		}
	}
	return out, nil
}

func (m *memInboxStore) SaveInbox(actorURL string, rec InboxRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recs[actorURL] = rec
	return nil
}

func (m *memInboxStore) ForgetInbox(actorURL string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.recs, actorURL)
	return nil
}

// actorServer serves actor documents at /users/<name> and counts fetches.
// "gone" answers 410, "down" answers 500.
func actorServer(t *testing.T, fetches *atomic.Int64) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		switch r.URL.Path {
		case "/users/gone":
			w.WriteHeader(http.StatusGone)
			return
		case "/users/down":
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/activity+json")
		fmt.Fprintf(w, `{"id":%q,"type":"Person","inbox":%q,"endpoints":{"sharedInbox":%q}}`,
			srv.URL+r.URL.Path, srv.URL+r.URL.Path+"/inbox", srv.URL+"/inbox")
	}))
	t.Cleanup(srv.Close)
	return srv
}

func recipientSet(ids ...string) map[string]struct{} {
	m := map[string]struct{}{}
	for _, id := range ids {
		m[id] = struct{}{}
	}
	return m
}

func TestResolveInboxes_UsesStoreAndFetchesOnlyMisses(t *testing.T) {
	var fetches atomic.Int64
	srv := actorServer(t, &fetches)
	store := &memInboxStore{recs: map[string]InboxRecord{
		// Fresh record on another server: must be used without a fetch.
		"https://remote.example/users/alice": {Inbox: "https://remote.example/users/alice/inbox", FetchedAt: time.Now()},
	}}
	f := &Federator{LocalDomain: "https://local.example", Inboxes: store}

	got := f.resolveInboxes(context.Background(), recipientSet(
		"https://remote.example/users/alice",
		srv.URL+"/users/bob",
		srv.URL+"/users/carol", // same server as bob: one shared inbox
		PublicURI,
		"https://local.example/users/me",
	))

	want := recipientSet("https://remote.example/users/alice/inbox", srv.URL+"/inbox")
	if len(got) != len(want) {
		t.Fatalf("inboxes = %v, want %v", got, want)
	}
	for inbox := range want {
		if _, ok := got[inbox]; !ok {
			t.Errorf("missing inbox %s in %v", inbox, got)
		}
	}
	if n := fetches.Load(); n != 2 {
		t.Errorf("actor fetches = %d, want 2 (bob and carol only)", n)
	}
	if rec, ok := store.recs[srv.URL+"/users/bob"]; !ok || rec.SharedInbox != srv.URL+"/inbox" {
		t.Errorf("fetched actor not stored: %+v", rec)
	}

	// Second fan-out: everything comes from the store.
	fetches.Store(0)
	InvalidateCache(srv.URL + "/users/bob")
	InvalidateCache(srv.URL + "/users/carol")
	f.resolveInboxes(context.Background(), recipientSet(srv.URL+"/users/bob", srv.URL+"/users/carol"))
	if n := fetches.Load(); n != 0 {
		t.Errorf("second fan-out fetched %d actors, want 0", n)
	}
}

func TestResolveInboxes_StaleRecordRefreshedOrKeptAsFallback(t *testing.T) {
	var fetches atomic.Int64
	srv := actorServer(t, &fetches)
	old := time.Now().Add(-2 * inboxMaxAge)
	store := &memInboxStore{recs: map[string]InboxRecord{
		srv.URL + "/users/bob":  {Inbox: "https://old.example/bob", FetchedAt: old},
		srv.URL + "/users/down": {Inbox: "https://old.example/down", FetchedAt: old},
		srv.URL + "/users/gone": {Inbox: "https://old.example/gone", FetchedAt: old},
	}}
	f := &Federator{LocalDomain: "https://local.example", Inboxes: store}

	got := f.resolveInboxes(context.Background(), recipientSet(
		srv.URL+"/users/bob", srv.URL+"/users/down", srv.URL+"/users/gone"))

	if _, ok := got[srv.URL+"/inbox"]; !ok {
		t.Errorf("stale record was not refreshed: %v", got)
	}
	if _, ok := got["https://old.example/down"]; !ok {
		t.Errorf("stale record should be the fallback when the refresh fails: %v", got)
	}
	if _, ok := got["https://old.example/gone"]; ok {
		t.Errorf("deleted actor must not be delivered to: %v", got)
	}
	if _, ok := store.recs[srv.URL+"/users/gone"]; ok {
		t.Error("deleted actor's record should be forgotten")
	}
}

func TestResolveInboxes_NoStore(t *testing.T) {
	var fetches atomic.Int64
	srv := actorServer(t, &fetches)
	f := &Federator{LocalDomain: "https://local.example"}
	got := f.resolveInboxes(context.Background(), recipientSet(srv.URL+"/users/bob"))
	if _, ok := got[srv.URL+"/inbox"]; !ok || len(got) != 1 {
		t.Errorf("inboxes = %v", got)
	}
}
