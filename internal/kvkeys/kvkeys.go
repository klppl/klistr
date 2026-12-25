// Package kvkeys names every key stored in the kv table, so the packages that
// read and write persistent state agree on the spelling in one place.
package kvkeys

// Relay configuration.
const (
	// NostrRelays is the comma-separated relay list managed from the admin UI.
	// When set it overrides the NOSTR_RELAY environment variable at startup.
	NostrRelays = "nostr_relays"
)

// Admin settings, written by PATCH /web/api/settings and loaded at startup by
// config.ApplyStoredSettings.
const (
	SettingShowSourceLink    = "setting_show_source_link"
	SettingAutoAcceptFollows = "setting_auto_accept_follows"
	SettingDisplayName       = "setting_display_name"
	SettingSummary           = "setting_summary"
	SettingPicture           = "setting_picture"
	SettingBanner            = "setting_banner"
	SettingExternalBaseURL   = "setting_external_base_url"
	SettingZapPubkey         = "setting_zap_pubkey"
	SettingZapSplit          = "setting_zap_split"
)

// Bridge state.
const (
	// MutedPubkeys is the comma-separated NIP-51 mute list last propagated.
	MutedPubkeys = "muted_pubkeys"

	// LastResyncAt and LastResyncCount record the last AP profile resync
	// (RFC3339 time and "ok/total").
	LastResyncAt    = "last_resync_at"
	LastResyncCount = "last_resync_count"

	// NostrLastSeenAt is the created_at (unix seconds) of the newest event of
	// the local user received from the relays. The subscription resumes just
	// past it after a restart.
	NostrLastSeenAt = "nostr_last_seen_at"

	// BskyLastSeenAt is the indexedAt of the newest processed notification;
	// notifications at or before it are skipped.
	BskyLastSeenAt = "bsky_last_seen_at"
	// BskyLastPollAt is the RFC3339 time of the last successful notification
	// poll, whether or not it returned anything new.
	BskyLastPollAt = "bsky_last_poll_at"
	// BskyTimelineLastSeenAt is the indexedAt of the newest bridged timeline post.
	BskyTimelineLastSeenAt = "bsky_timeline_last_seen_at"
)

// Per-account Bluesky keys: a fixed prefix followed by a handle or DID.
const (
	// BskyFollowerHandlePrefix + DID → handle of an inbound Bluesky follower.
	BskyFollowerHandlePrefix = "bsky_follower_handle_"

	bskyDIDPrefix          = "bsky_did_"
	bskyFollowPrefix       = "bsky_follow_"
	bskyFollowHandlePrefix = "bsky_follow_handle_"
)

// BskyDID is the key mapping a Bluesky handle to its DID (for NIP-05 lookups).
func BskyDID(handle string) string { return bskyDIDPrefix + handle }

// BskyFollow is the key holding the follow record's rkey for a followed DID,
// needed to delete the follow later.
func BskyFollow(did string) string { return bskyFollowPrefix + did }

// BskyFollowHandle is the key holding the display handle of a followed DID.
func BskyFollowHandle(did string) string { return bskyFollowHandlePrefix + did }

// BskyFollowerHandle is the key holding the handle of an inbound follower DID.
func BskyFollowerHandle(did string) string { return BskyFollowerHandlePrefix + did }
