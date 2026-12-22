package lifecycle

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestConfigFileMessaging pins the legacy messaging.webhook contract
// (§13.1): off and the adapter sub-keys are accepted and ignored with a
// warning per key, on fails with the removal and migration message, and
// no warning or refusal quotes a URL or secret.
func TestConfigFileMessaging(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	load := func(text string) (FileConfig, error) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return LoadConfigFile(path)
	}

	cfg, err := load("notify = none\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) != 0 {
		t.Errorf("Warnings with no messaging keys = %v, want none", cfg.Warnings)
	}

	const secret = "hush-hush-42"
	const url = "https://relay.example.com/hook?token=tok-99"
	subKeys := "messaging.webhook.url = " + url + "\nmessaging.webhook.secret = " + secret +
		"\nmessaging.webhook.listen = 127.0.0.1:8787\nmessaging.webhook.identity.sam@chat = https://example.invalid/p.git/product\n"
	cfg, err = load("messaging.webhook = off\n" + subKeys)
	if err != nil {
		t.Fatalf("off with sub-keys: %v", err)
	}
	if len(cfg.Warnings) != 5 {
		t.Fatalf("Warnings = %v, want one for off and four sub-keys", cfg.Warnings)
	}
	for _, key := range []string{"messaging.webhook = off", "messaging.webhook.url", "messaging.webhook.secret", "messaging.webhook.listen", "messaging.webhook.identity.sam@chat"} {
		if !hasWarning(cfg.Warnings, key) {
			t.Errorf("Warnings = %v, want one naming %s", cfg.Warnings, key)
		}
	}
	for _, w := range cfg.Warnings {
		if strings.Contains(w, secret) || strings.Contains(w, url) || strings.Contains(w, "example.invalid") {
			t.Errorf("warning quotes a URL or secret: %s", w)
		}
	}

	// Sub-keys alone leave the adapter off by default and are ignored too,
	// without validating values no adapter will ever read.
	cfg, err = load("messaging.webhook.url = http://relay.example.com/" + secret + "\nmessaging.webhook.listen = 0.0.0.0:8787\n")
	if err != nil || len(cfg.Warnings) != 2 {
		t.Errorf("sub-keys alone = %v, %v; want accepted with two warnings", cfg.Warnings, err)
	}

	for _, tc := range []struct{ name, text, want string }{
		{"on without url", "messaging.webhook = on\nmessaging.webhook.secret = " + secret + "\n", "messaging webhook and Matrix adapters were removed"},
		{"on with url", "messaging.webhook = on\n" + subKeys, "notify.webhook"},
		{"on|off", "messaging.webhook = yes\n", "messaging.webhook: want on or off"},
		{"unknown key", "messaging.slack = on\n", "unknown messaging key"},
		{"unknown webhook key", "messaging.webhook.typo = 1\n", "unknown messaging key"},
		{"empty identity", "messaging.webhook.identity. = acme/product\n", "unknown messaging key"},
	} {
		_, err := load(tc.text)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
			continue
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "relay.example.com") {
			t.Errorf("%s: the refusal quotes the url or secret: %v", tc.name, err)
		}
	}
}

// TestLogConfigWarnings checks the engine start-up warning path without
// starting an engine: the file's warnings reach the engine's logger.
func TestLogConfigWarnings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte("messaging.webhook = off\nmessaging.webhook.secret = hush-hush-42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	logConfigWarnings(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), cfg.Warnings)
	out := buf.String()
	if strings.Count(out, "level=WARN") != 2 ||
		!strings.Contains(out, "messaging.webhook = off") ||
		!strings.Contains(out, "messaging.webhook.secret") ||
		!strings.Contains(out, "messaging webhook and Matrix adapters were removed") {
		t.Errorf("logged warnings = %q, want both legacy warnings", out)
	}
	if strings.Contains(out, "hush-hush-42") {
		t.Errorf("logged warnings quote the secret: %q", out)
	}
}

func hasWarning(warnings []string, substr string) bool {
	for _, w := range warnings {
		if strings.Contains(w, substr) {
			return true
		}
	}
	return false
}
