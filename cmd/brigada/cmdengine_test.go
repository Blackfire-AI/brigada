package main

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestEngineConfigCarriesLegacyMessagingWarnings checks the engine start-up
// path without starting an engine: legacy messaging.* keys in the config
// file load with warnings, and engineConfig passes them to lifecycle.Run.
func TestEngineConfigCarriesLegacyMessagingWarnings(t *testing.T) {
	state := testsupport.ShortStateDir(t)
	config := filepath.Join(state, "machine-config")
	text := "messaging.webhook = off\nmessaging.matrix.appservice = on\n"
	if err := os.WriteFile(config, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	fs := newFlagSet("engine", "brigada engine", "")
	common := addCommon(fs)
	if code, stop := common.parse(io.Discard, io.Discard, []string{"--state-dir", state, "--config", config}); stop {
		t.Fatalf("parse: %d", code)
	}
	rt, code := resolveRuntime(common, io.Discard)
	if code != 0 {
		t.Fatalf("resolveRuntime: %d", code)
	}
	wc := engineConfig(rt, 0)
	if len(wc.Warnings) != 2 || !slices.Equal(wc.Warnings, rt.file.Warnings) ||
		!strings.Contains(wc.Warnings[0], "messaging.webhook = off") ||
		!strings.Contains(wc.Warnings[1], "messaging.matrix.appservice") {
		t.Errorf("engineConfig Warnings = %v, want the legacy messaging warnings", wc.Warnings)
	}
}
