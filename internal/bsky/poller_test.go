package bsky

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/nbd-wtf/go-nostr"
)

// fakeSigner stamps events with a pubkey instead of really signing them:
// "local" for the user, "derived:<id>" for a bridged author.
type fakeSigner struct{}

func (fakeSigner) SignAsUser(e *nostr.Event) error {
	e.PubKey = "local"
	e.ID = e.GetID()
	return nil
}

func (fakeSigner) Sign(e *nostr.Event, id string) error {
	e.PubKey = "derived:" + id
	e.ID = e.GetID()
	return nil
}

func (fakeSigner) CreateDMToSelf(string) (*nostr.Event, error) {
	return &nostr.Event{Kind: 4, PubKey: "local"}, nil
}

type fakePublisher struct{ events []*nostr.Event }

func (f *fakePublisher) Publish(_ context.Context, e *nostr.Event) error {
	f.events = append(f.events, e)
	return nil
}

func (f *fakePublisher) ofKind(kind int) []*nostr.Event {
	var out []*nostr.Event
	for _, e := range f.events {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func tagValue(e *nostr.Event, name string) string {
	for _, tag := range e.Tags {
		if len(tag) >= 2 && tag[0] == name {
			return tag[1]
		}
	}
	return ""
}

func newTestPoller(t *testing.T) (*Poller, *fakePublisher, *memStore) {
	t.Helper()
	poster, store := newTestPoster(t, &fakePDS{})
	pub := &fakePublisher{}
	return &Poller{
		Client:         poster.Client,
		Publisher:      pub,
		Signer:         fakeSigner{},
		Store:          store,
		LocalPubKey:    "local",
		ShowSourceLink: &atomic.Bool{},
	}, pub, store
}

// A Bluesky like or repost of one of our bridged notes becomes a reaction or
// repost from the Bluesky user (a derived key) that points at the Nostr note.
// It used to be signed as the local user and to e-tag the like record's AT URI.
func TestLikeAndRepostNotificationsTargetTheNostrNote(t *testing.T) {
	for reason, kind := range map[string]int{"like": 7, "repost": 6} {
		p, pub, store := newTestPoller(t)
		const subject = "at://did:plc:me/app.bsky.feed.post/mine"
		store.AddObject(subject, "mynote")

		n := &Notification{
			URI:           "at://did:plc:fan/app.bsky.feed." + reason + "/abc",
			Reason:        reason,
			ReasonSubject: subject,
			Author:        NotifAuthor{DID: "did:plc:fan", Handle: "fan.test"},
		}
		if !p.handleNotification(context.Background(), n) {
			t.Fatalf("%s: notification was not processed", reason)
		}

		events := pub.ofKind(kind)
		if len(events) != 1 {
			t.Fatalf("%s: published %d kind-%d events, want 1", reason, len(events), kind)
		}
		e := events[0]
		if e.PubKey != "derived:did:plc:fan" {
			t.Errorf("%s: signed by %q, want the Bluesky user's derived key", reason, e.PubKey)
		}
		if got := tagValue(e, "e"); got != "mynote" {
			t.Errorf("%s: e-tag = %q, want the Nostr note ID", reason, got)
		}
		if got := tagValue(e, "p"); got != "local" {
			t.Errorf("%s: p-tag = %q, want the note author", reason, got)
		}

		// Seeing the same notification again must not publish a second event.
		p.handleNotification(context.Background(), n)
		if got := len(pub.ofKind(kind)); got != 1 {
			t.Errorf("%s: %d events after a repeat, want 1", reason, got)
		}
	}
}

// A like of a post we never bridged has nothing to point at on Nostr.
func TestLikeOfUnbridgedPostIsSkipped(t *testing.T) {
	p, pub, _ := newTestPoller(t)
	n := &Notification{
		URI:           "at://did:plc:fan/app.bsky.feed.like/abc",
		Reason:        "like",
		ReasonSubject: "at://did:plc:me/app.bsky.feed.post/native",
		Author:        NotifAuthor{DID: "did:plc:fan", Handle: "fan.test"},
	}
	if !p.handleNotification(context.Background(), n) {
		t.Fatal("skip must still advance the cursor")
	}
	if len(pub.ofKind(7)) != 0 {
		t.Fatal("published a reaction with no target")
	}
}
