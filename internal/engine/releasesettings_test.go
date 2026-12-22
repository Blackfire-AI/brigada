package engine

import (
	"errors"
	"strings"
	"testing"
)

const releaseCheckName = "ci / build (push)"

func TestReleaseSettingsDefaults(t *testing.T) {
	e := newEnv(t)
	ps := e.set(map[string]string{SettingRequireIssue: "false"})
	for k, want := range map[string]string{
		SettingGateRelease: "never", SettingAfterReleaseLabel: "git", SettingReleaseNotify: "none",
		SettingAfterRelease: "none", SettingReleaseCITimeout: "60", SettingReleaseRequiredCheck: "none",
	} {
		if s := settingOf(t, ps, k); s.Value != want || !s.Default {
			t.Errorf("%s = %+v, want default %q", k, s, want)
		}
	}
}

func TestReleaseSettingsSetAndShow(t *testing.T) {
	e := newEnv(t)
	ps := e.set(map[string]string{
		SettingGateRelease: "never", SettingAfterReleaseLabel: " deploy-box ",
		SettingAfterRelease: " make ship ", SettingReleaseCITimeout: "90",
		SettingReleaseRequiredCheck: releaseCheckName + "+lint / unit (pull_request)",
	})
	for k, want := range map[string]string{
		SettingGateRelease: "never", SettingAfterReleaseLabel: "deploy-box",
		SettingAfterRelease: "make ship", SettingReleaseCITimeout: "90",
		SettingReleaseRequiredCheck: releaseCheckName + "+lint / unit (pull_request)",
	} {
		if s := settingOf(t, ps, k); s.Value != want || s.Default || s.Source != SourceLocal {
			t.Errorf("%s = %+v, want local %q", k, s, want)
		}
	}
	// An empty value resets a key.
	ps = e.set(map[string]string{SettingReleaseCITimeout: ""})
	if s := settingOf(t, ps, SettingReleaseCITimeout); s.Value != "60" || !s.Default {
		t.Errorf("reset timeout = %+v", s)
	}
}

func TestReleaseSettingsRefuseBadValues(t *testing.T) {
	for _, c := range []struct{ key, val string }{
		{SettingGateRelease, "sometimes"}, {SettingGateRelease, "AUTO"},
		{SettingAfterReleaseLabel, "two labels"}, {SettingAfterReleaseLabel, "-x"},
		{SettingReleaseNotify, "a+"}, {SettingReleaseNotify, "a b"},
		{SettingReleaseCITimeout, "0"}, {SettingReleaseCITimeout, "-5"}, {SettingReleaseCITimeout, "1.5"}, {SettingReleaseCITimeout, "soon"},
		{SettingReleaseRequiredCheck, "a++b"}, {SettingReleaseRequiredCheck, "a\x00b"},
	} {
		if err := ValidateSettingValue(c.key, c.val); !errors.Is(err, ErrInvalidSetting) {
			t.Errorf("%s=%q: err = %v, want ErrInvalidSetting", c.key, c.val, err)
		}
	}
}

func TestReleaseCheckNameRoundTrip(t *testing.T) {
	// Set and show.
	e := newEnv(t)
	ps := e.set(map[string]string{SettingReleaseRequiredCheck: releaseCheckName + "+deploy"})
	if s := settingOf(t, ps, SettingReleaseRequiredCheck); s.Value != releaseCheckName+"+deploy" {
		t.Errorf("show after set = %q", s.Value)
	}
	// Import, from a block list, a flow list with quoting and a bare scalar.
	for name, file := range map[string]string{
		"block":  "release_required_checks:\n  - " + releaseCheckName + "\n  - deploy\n",
		"flow":   "release_required_checks: [\"" + releaseCheckName + "\", deploy]\n",
		"scalar": "release_required_checks: " + releaseCheckName + "+deploy\n",
	} {
		e := newEnv(t)
		res := e.importCfg(cfgFile(file), false)
		if s := settingOf(t, *res.Settings, SettingReleaseRequiredCheck); s.Value != releaseCheckName+"+deploy" || s.Source != SourceImported {
			t.Errorf("%s import = %+v", name, s)
		}
	}
	// A context holding the list separator cannot be written; the file says so.
	if _, err := ParseProjectConfig(cfgFile("release_required_checks:\n  - a+b\n")); err == nil || !strings.Contains(err.Error(), "separates list items") {
		t.Errorf("a+b in a file: err = %v", err)
	}
}

func TestReleaseSharedKeysImport(t *testing.T) {
	e := newEnv(t)
	res := e.importCfg(cfgFile("after_release: .brigada/ship.sh\nrelease_ci_timeout_minutes: 120\nrelease_required_checks: [ci]\n"), false)
	for k, v := range map[string]string{SettingAfterRelease: ".brigada/ship.sh", SettingReleaseCITimeout: "120", SettingReleaseRequiredCheck: "ci"} {
		if s := settingOf(t, *res.Settings, k); s.Value != v || s.Source != SourceImported {
			t.Errorf("%s = %+v, want %q imported", k, s, v)
		}
	}
	for _, bad := range []string{"release_ci_timeout_minutes: 0\n", "release_ci_timeout_minutes: soon\n", "release_ci_timeout_minutes: \"5\"\n", "release_required_checks: []\n"} {
		if _, err := ParseProjectConfig(cfgFile(bad)); err == nil {
			t.Errorf("%q parsed, want a refusal", bad)
		}
	}
}

func TestReleaseLocalOnlyKeysRefusedInSharedFile(t *testing.T) {
	for _, k := range []string{SettingGateRelease, SettingAfterReleaseLabel, SettingReleaseNotify} {
		_, err := ParseProjectConfig(cfgFile(k + ": never\n"))
		if err == nil || !strings.Contains(err.Error(), k) || !strings.Contains(err.Error(), "local-only") {
			t.Errorf("%s in project.yaml: err = %v, want a local-only refusal naming the key", k, err)
		}
	}
}

func TestReleaseGateNeedsReadableCI(t *testing.T) {
	const githubRepo = "https://github.com/o/r.git"
	set := func(e *env, repo string, v map[string]string) (ProjectSettings, error) {
		return e.eng.SetProjectSettings(e.ctx, repo, v)
	}
	for _, c := range []struct {
		name, repo string
		pre        map[string]string
		want       string
	}{
		{"tracker none", envRepo, map[string]string{SettingTracker: "none"}, "is none"},
		{"tracker github", envRepo, map[string]string{SettingTracker: "github"}, "reading CI from GitHub is not built"},
		{"unset on github.com", githubRepo, nil, "github.com"},
		{"unset elsewhere", envRepo, nil, "not on GitHub"},
	} {
		for _, gate := range []string{GateAuto, GateAsk} {
			e := newEnv(t)
			if c.pre != nil {
				if _, err := set(e, c.repo, c.pre); err != nil {
					t.Fatalf("%s: %v", c.name, err)
				}
			}
			_, err := set(e, c.repo, map[string]string{SettingGateRelease: gate})
			if !errors.Is(err, ErrInvalidSetting) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s, %s: err = %v, want a refusal containing %q", c.name, gate, err, c.want)
			}
			ps, err := set(e, c.repo, map[string]string{SettingGateRelease: GateNever})
			if err != nil {
				t.Fatalf("%s: never refused: %v", c.name, err)
			}
			if s := settingOf(t, ps, SettingGateRelease); s.Value != "never" {
				t.Errorf("%s: gate_release = %+v", c.name, s)
			}
		}
	}

	// A gitea tracker with a URL reads CI; so does one set in the same call.
	for _, gate := range []string{GateAuto, GateAsk} {
		e := newEnv(t)
		if _, err := set(e, envRepo, map[string]string{SettingTracker: "gitea", SettingTrackerURL: "https://forge.example.invalid"}); err != nil {
			t.Fatal(err)
		}
		ps, err := set(e, envRepo, map[string]string{SettingGateRelease: gate})
		if err != nil {
			t.Fatalf("gitea, %s: %v", gate, err)
		}
		if s := settingOf(t, ps, SettingGateRelease); s.Value != gate || s.Source != SourceLocal {
			t.Errorf("gate_release = %+v", s)
		}
		e = newEnv(t)
		if _, err := set(e, envRepo, map[string]string{SettingGateRelease: gate, SettingTracker: "gitea", SettingTrackerURL: "https://forge.example.invalid"}); err != nil {
			t.Errorf("gitea in the same call, %s: %v", gate, err)
		}
	}
}

func TestReleaseGateWarnsOnLaterTrackerChange(t *testing.T) {
	e := newEnv(t)
	if _, err := e.eng.SetProjectSettings(e.ctx, envRepo, map[string]string{SettingTracker: "gitea", SettingTrackerURL: "https://forge.example.invalid", SettingGateRelease: GateAsk}); err != nil {
		t.Fatal(err)
	}
	ps := e.set(map[string]string{SettingTracker: "none"})
	if !strings.Contains(ps.Warning, SettingGateRelease) {
		t.Errorf("warning = %q, want it to name gate_release", ps.Warning)
	}
	if s := settingOf(t, ps, SettingTracker); s.Value != "none" {
		t.Errorf("the change was refused: tracker = %+v", s)
	}
	if s := settingOf(t, ps, SettingGateRelease); s.Value != "ask" {
		t.Errorf("gate_release = %+v, want ask kept", s)
	}
	// A readable tracker, or a gate of never, earns none.
	if ps = e.set(map[string]string{SettingTracker: "gitea"}); strings.Contains(ps.Warning, SettingGateRelease) {
		t.Errorf("warning = %q on a gitea tracker", ps.Warning)
	}
	e.set(map[string]string{SettingGateRelease: GateNever})
	if ps = e.set(map[string]string{SettingTracker: "none"}); strings.Contains(ps.Warning, SettingGateRelease) {
		t.Errorf("warning = %q with gate never", ps.Warning)
	}
}
