package config

import (
	"strings"
	"testing"

	"github.com/klppl/klistr/internal/kvkeys"
)

// validCfg returns a Config that passes Validate() unmodified — tests then
// mutate one field and assert the expected error/warn behavior.
func validCfg() *Config {
	return &Config{
		LocalDomain:     "https://yourdomain.com",
		NostrRelays:     []string{"wss://relay.example"},
		Port:            "8000",
		ExternalBaseURL: "https://njump.me",
		ZapSplit:        0.1,
	}
}

func TestValidate_BaseCaseAccepts(t *testing.T) {
	if err := validCfg().Validate(); err != nil {
		t.Fatalf("baseline cfg should validate: %v", err)
	}
}

func TestValidate_RejectsBadLocalDomain(t *testing.T) {
	c := validCfg()
	c.LocalDomain = "not-a-url"
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "LOCAL_DOMAIN") {
		t.Errorf("expected LOCAL_DOMAIN error, got: %v", err)
	}
}

func TestValidate_RejectsInsecureRelay(t *testing.T) {
	c := validCfg()
	c.NostrRelays = []string{"ws://public-relay.example"}
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "NOSTR_RELAY") {
		t.Errorf("expected NOSTR_RELAY error, got: %v", err)
	}
}

func TestValidate_AcceptsLoopbackWS(t *testing.T) {
	c := validCfg()
	c.NostrRelays = []string{"ws://localhost:7777"}
	if err := c.Validate(); err != nil {
		t.Errorf("loopback ws:// should be allowed: %v", err)
	}
}

func TestValidate_RejectsBadPort(t *testing.T) {
	c := validCfg()
	c.Port = "abc"
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "PORT") {
		t.Errorf("expected PORT error, got: %v", err)
	}
}

func TestValidate_RejectsBadZapSplit(t *testing.T) {
	c := validCfg()
	c.ZapSplit = 10 // forgot to divide by 100
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "ZAP_SPLIT") {
		t.Errorf("expected ZAP_SPLIT error, got: %v", err)
	}
}

func TestValidate_RejectsInvalidBskyPDS(t *testing.T) {
	c := validCfg()
	c.BskyIdentifier = "user.bsky.social"
	c.BskyAppPassword = "xxxx-xxxx-xxxx-xxxx"
	c.BskyPDSURL = "http://example.com" // non-https, non-loopback
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "BSKY_PDS_URL") {
		t.Errorf("expected BSKY_PDS_URL error, got: %v", err)
	}
}

func TestValidate_BskyPDSIgnoredWhenBskyDisabled(t *testing.T) {
	c := validCfg()
	// Bsky credentials not set, so BskyPDSURL shouldn't be validated.
	c.BskyPDSURL = "garbage"
	if err := c.Validate(); err != nil {
		t.Errorf("BskyPDSURL should be ignored when Bsky disabled: %v", err)
	}
}

func TestValidate_CollectsAllErrors(t *testing.T) {
	c := &Config{
		LocalDomain:     "bad",
		NostrRelays:     []string{"http://x"},
		Port:            "nope",
		ExternalBaseURL: "https://njump.me",
		ZapSplit:        -1,
	}
	err := c.Validate()
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	// All four issues should appear in one error.
	for _, want := range []string{"LOCAL_DOMAIN", "NOSTR_RELAY", "PORT", "ZAP_SPLIT"} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %s in: %s", want, msg)
		}
	}
}

func TestApplyStoredSettings(t *testing.T) {
	stored := map[string]string{
		kvkeys.SettingDisplayName:     "Stored Name",
		kvkeys.SettingSummary:         "", // deliberately cleared in the admin UI
		kvkeys.SettingShowSourceLink:  "true",
		kvkeys.SettingExternalBaseURL: "", // empty: keep the env value
		kvkeys.SettingZapSplit:        "0.25",
	}
	get := func(key string) (string, bool) { v, ok := stored[key]; return v, ok }

	cfg := &Config{
		NostrDisplayName: "Env Name",
		NostrSummary:     "Env bio",
		NostrPicture:     "https://env.example/pic.png",
		ExternalBaseURL:  "https://njump.me",
		ZapSplit:         0.1,
	}
	if autoAccept := cfg.ApplyStoredSettings(get); !autoAccept {
		t.Error("auto-accept follows should default to true when never saved")
	}

	if cfg.NostrDisplayName != "Stored Name" {
		t.Errorf("display name = %q", cfg.NostrDisplayName)
	}
	if cfg.NostrSummary != "" {
		t.Errorf("a stored empty summary should clear the env value; got %q", cfg.NostrSummary)
	}
	if cfg.NostrPicture != "https://env.example/pic.png" {
		t.Errorf("picture with no stored value changed to %q", cfg.NostrPicture)
	}
	if !cfg.ShowSourceLink {
		t.Error("show source link should be true")
	}
	if cfg.ExternalBaseURL != "https://njump.me" {
		t.Errorf("external base URL = %q, want env value kept", cfg.ExternalBaseURL)
	}
	if cfg.ZapSplit != 0.25 {
		t.Errorf("zap split = %v", cfg.ZapSplit)
	}

	stored[kvkeys.SettingAutoAcceptFollows] = "false"
	if cfg.ApplyStoredSettings(get) {
		t.Error("stored auto-accept=false was ignored")
	}
}
