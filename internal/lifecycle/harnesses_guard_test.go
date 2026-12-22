package lifecycle

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

const wantEnvHarnessRefusal = "want env.<harness>.<VAR> with a harness of claude, codex, kimi, opencode, dsh or qwen-code"

func TestHarnessGuardEnvRefusalMessage(t *testing.T) {
	err := setEnvRef(&FileConfig{}, "env.nobody.SOME_VAR", "keychain:x")
	if err == nil || err.Error() != wantEnvHarnessRefusal {
		t.Errorf("setEnvRef error = %v; want %q", err, wantEnvHarnessRefusal)
	}
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte("env.nobody.SOME_VAR = keychain:x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = LoadConfigFile(path)
	wantSuffix := "env.nobody.SOME_VAR: " + wantEnvHarnessRefusal
	if err == nil || !strings.HasSuffix(err.Error(), wantSuffix) {
		t.Errorf("LoadConfigFile error = %v; want suffix %q", err, wantSuffix)
	}
}

func TestHarnessGuardEnvKnownHarnesses(t *testing.T) {
	keys := slices.Collect(maps.Keys(envKnownHarnesses))
	missing, extra := testsupport.SetDiff(keys, adapter.HarnessNames())
	if len(missing) > 0 || len(extra) > 0 {
		t.Errorf("envKnownHarnesses keys = %v; missing %v, extra %v", keys, missing, extra)
	}
}

func TestHarnessGuardEnvAcceptsEveryHarness(t *testing.T) {
	for _, harness := range adapter.HarnessNames() {
		t.Run(harness, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config")
			line := "env." + harness + ".SOME_VAR = keychain:x\n"
			if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfigFile(path)
			if err != nil {
				t.Fatalf("LoadConfigFile(%q): %v", line, err)
			}
			if got := cfg.Env[harness]["SOME_VAR"]; got != "keychain:x" {
				t.Errorf("cfg.Env[%q][SOME_VAR] = %q; want keychain:x", harness, got)
			}
		})
	}
}
