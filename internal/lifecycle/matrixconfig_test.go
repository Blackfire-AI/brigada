package lifecycle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestConfigFileMatrix pins the legacy messaging.matrix contract (§13.1):
// off and the adapter sub-keys are accepted and ignored with a warning per
// key, on fails with the removal and migration message, and no warning or
// refusal quotes a token or homeserver.
func TestConfigFileMatrix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	load := func(text string) (FileConfig, error) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return LoadConfigFile(path)
	}

	const token = "matrix-hush-42"
	const regToken = "matrix-reg-hush-7"
	const home = "https://matrix.example.org"
	subKeys := "messaging.matrix.homeserver = " + home +
		"\nmessaging.matrix.registration_token = " + regToken +
		"\nmessaging.matrix.appservice = on\nmessaging.matrix.token.@bot:example.org = " + token + "\n"
	cfg, err := load("messaging.matrix = off\n" + subKeys)
	if err != nil {
		t.Fatalf("off with sub-keys: %v", err)
	}
	if len(cfg.Warnings) != 5 {
		t.Fatalf("Warnings = %v, want one for off and four sub-keys", cfg.Warnings)
	}
	for _, key := range []string{"messaging.matrix = off", "messaging.matrix.homeserver", "messaging.matrix.registration_token", "messaging.matrix.appservice", "messaging.matrix.token.@bot:example.org"} {
		if !hasWarning(cfg.Warnings, key) {
			t.Errorf("Warnings = %v, want one naming %s", cfg.Warnings, key)
		}
	}
	for _, w := range cfg.Warnings {
		if strings.Contains(w, token) || strings.Contains(w, regToken) || strings.Contains(w, home) {
			t.Errorf("warning quotes a token or homeserver: %s", w)
		}
	}

	// Sub-keys alone leave Matrix off by default and are ignored without
	// validating values no adapter will ever read.
	cfg, err = load("messaging.matrix.homeserver = http://matrix.example.org/" + token + "\nmessaging.matrix.appservice = on\n")
	if err != nil || len(cfg.Warnings) != 2 {
		t.Errorf("sub-keys alone = %v, %v; want accepted with two warnings", cfg.Warnings, err)
	}

	for _, tc := range []struct{ name, text, want string }{
		{"on", "messaging.matrix = on\n" + subKeys, "messaging webhook and Matrix adapters were removed"},
		{"on|off", "messaging.matrix = yes\n", "messaging.matrix: want on or off"},
		{"unknown matrix key", "messaging.matrix.secret = " + token + "\n", "unknown messaging key"},
		{"empty account", "messaging.matrix.token. = " + token + "\n", "unknown messaging key"},
		{"unknown messaging key", "messaging.slack = on\n", "unknown messaging key"},
	} {
		_, err := load(tc.text)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
			continue
		}
		if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "matrix.example.org") {
			t.Errorf("%s: the refusal quotes the token or homeserver: %v", tc.name, err)
		}
		if tc.name == "unknown matrix key" || tc.name == "unknown messaging key" {
			for _, key := range []string{"messaging.matrix", "messaging.matrix.homeserver", "messaging.matrix.token.<account>", "messaging.matrix.registration_token", "messaging.matrix.appservice", "messaging.webhook"} {
				if !strings.Contains(err.Error(), key) {
					t.Errorf("%s: the refusal does not name %s: %v", tc.name, key, err)
				}
			}
		}
	}

	_, err = load("frobnicate = 1\n")
	if err == nil || !strings.Contains(err.Error(), "messaging.matrix") {
		t.Errorf("unknown key outside messaging = %v, want the legacy matrix keys named", err)
	}
}
