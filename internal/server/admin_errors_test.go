package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gonostr "github.com/nbd-wtf/go-nostr"
)

type nopFollowPublisher struct{}

func (nopFollowPublisher) SignAsUser(*gonostr.Event) error               { return nil }
func (nopFollowPublisher) Sign(*gonostr.Event, string) error             { return nil }
func (nopFollowPublisher) Publish(context.Context, *gonostr.Event) error { return nil }

// TestAdminAPI_ErrorsAreJSON checks that validation failures across the admin
// API use the one {"error": "..."} shape the dashboard reads.
func TestAdminAPI_ErrorsAreJSON(t *testing.T) {
	withPublisher := newTestServer(t)
	withPublisher.followPublisher = nopFollowPublisher{}
	bare := newTestServer(t)

	tests := []struct {
		name    string
		handler http.HandlerFunc
		body    string
		status  int
		wantErr string
	}{
		{"follow without publisher", bare.handleAddFollow, `{}`, 503, "follow publisher not configured"},
		{"follow bad JSON", withPublisher.handleAddFollow, `{`, 400, "invalid JSON body"},
		{"follow empty handle", withPublisher.handleAddFollow, `{"handle":" @ ","bridge":"fediverse"}`, 400, "handle required"},
		{"follow unknown bridge", withPublisher.handleAddFollow, `{"handle":"a@b.example","bridge":"x"}`, 400, "bridge must be 'fediverse' or 'bsky'"},
		{"unfollow bsky unconfigured", withPublisher.handleRemoveFollow, `{"handle":"a.example","bridge":"bsky"}`, 503, "Bluesky not configured"},
		{"relay without manager", bare.handleAddRelay, `{"url":"wss://r.example"}`, 503, "relay manager not available"},
		{"import without handles", withPublisher.handleImportFollowing, `{"handles":[" ","@"]}`, 400, "no handles provided"},
		{"settings bad JSON", bare.handleUpdateSettings, `{`, 400, "invalid JSON body"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			tc.handler(rec, httptest.NewRequest("POST", "/web/api/x", strings.NewReader(tc.body)))
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.status, rec.Body)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
			var body struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error != tc.wantErr {
				t.Errorf("body = %s, want error %q", rec.Body, tc.wantErr)
			}
		})
	}
}
