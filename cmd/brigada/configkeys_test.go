package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/caps"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/notify"
	"github.com/Blackfire-AI/brigada/internal/runner"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// These tests pin the hops a config-file key travels: from loadConfigFile's
// switch through resolveRuntime and engineConfig to the family's real
// terminal point. The canonical family set is derived from the loader's
// switch by go/ast, so a newly accepted case clause needs a row here, a
// COMPATIBILITY key and a GUIDE row before the guards pass. engine.New is
// never called here; its own reflection guard owns the post-New copies.

// configSrc is absolute, resolved at start: other tests change directory.
var configSrc, configSrcErr = filepath.Abs("../../internal/lifecycle/config.go")

// keyFamily is one non-default case clause of loadConfigFile's key switch:
// the literal keys it tests, the prefixes it accepts, and the extra
// Contains/HasSuffix qualifiers the tracker clauses carry so the three
// tracker forms stay distinct.
type keyFamily struct {
	literals  []string
	prefixes  []string
	contains  []string
	hasSuffix []string
}

func (f keyFamily) name() string {
	parts := slices.Concat(f.literals, f.prefixes)
	for _, c := range f.contains {
		parts = append(parts, "contains:"+c)
	}
	for _, s := range f.hasSuffix {
		parts = append(parts, "suffix:"+s)
	}
	return strings.Join(parts, " ")
}

// matches is the loader's dispatch rule for one clause: a literal equals
// the key, or a prefix holds with every qualifier.
func (f keyFamily) matches(key string) bool {
	if slices.Contains(f.literals, key) {
		return true
	}
	for _, p := range f.prefixes {
		if !strings.HasPrefix(key, p) {
			continue
		}
		ok := true
		for _, c := range f.contains {
			ok = ok && strings.Contains(key, c)
		}
		for _, s := range f.hasSuffix {
			ok = ok && strings.HasSuffix(key, s)
		}
		if ok {
			return true
		}
	}
	return false
}

// matchesByLiteralOrPrefix is the coarser match the refusal cross-check
// uses: the qualifiers ignored.
func (f keyFamily) matchesByLiteralOrPrefix(key string) bool {
	if slices.Contains(f.literals, key) {
		return true
	}
	for _, p := range f.prefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// projectKey returns the index of the first clause, in source order, that
// accepts key, or -1 when none does.
func projectKey(fams []keyFamily, key string) int {
	for i, f := range fams {
		if f.matches(key) {
			return i
		}
	}
	return -1
}

// deriveKeyFamilies reads the canonical family set from loadConfigFile's
// tagless key switch, one entry per non-default clause in source order.
func deriveKeyFamilies(t *testing.T) []keyFamily {
	t.Helper()
	if configSrcErr != nil {
		t.Fatal(configSrcErr)
	}
	file, err := parser.ParseFile(token.NewFileSet(), configSrc, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var fn *ast.FuncDecl
	for _, d := range file.Decls {
		if f, ok := d.(*ast.FuncDecl); ok && f.Name.Name == "loadConfigFile" {
			fn = f
		}
	}
	if fn == nil {
		t.Fatalf("loadConfigFile not found in %s", configSrc)
	}
	var sw *ast.SwitchStmt
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if sw != nil {
			return false
		}
		if s, ok := n.(*ast.SwitchStmt); ok && s.Tag == nil {
			sw = s
		}
		return true
	})
	if sw == nil {
		t.Fatalf("loadConfigFile in %s has no tagless key switch", configSrc)
	}
	var fams []keyFamily
	for _, stmt := range sw.Body.List {
		cc, ok := stmt.(*ast.CaseClause)
		if !ok {
			t.Fatalf("key switch: unexpected statement %T", stmt)
		}
		if len(cc.List) == 0 {
			continue // the default clause
		}
		var fam keyFamily
		for _, expr := range cc.List {
			if err := collectKeyTerms(&fam, expr); err != nil {
				t.Fatalf("key switch clause %d (%s): %v", len(fams)+1, fam.name(), err)
			}
		}
		if len(fam.literals) == 0 && len(fam.prefixes) == 0 {
			t.Fatalf("key switch clause %d: no literal or prefix found", len(fams)+1)
		}
		fams = append(fams, fam)
	}
	if len(fams) < 20 {
		t.Fatalf("derived only %d key families from %s", len(fams), configSrc)
	}
	return fams
}

// collectKeyTerms gathers the literal, prefix and qualifier terms of one
// case expression: a `key == "..."` test, a strings.HasPrefix/Contains/
// HasSuffix call on key, or an && of those.
func collectKeyTerms(fam *keyFamily, expr ast.Expr) error {
	switch e := expr.(type) {
	case *ast.BinaryExpr:
		switch e.Op {
		case token.LAND:
			if err := collectKeyTerms(fam, e.X); err != nil {
				return err
			}
			return collectKeyTerms(fam, e.Y)
		case token.EQL:
			ident, ok := e.X.(*ast.Ident)
			lit, ok2 := e.Y.(*ast.BasicLit)
			if !ok || ident.Name != "key" || !ok2 || lit.Kind != token.STRING {
				return fmt.Errorf("unexpected equality %v", expr)
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				return err
			}
			fam.literals = append(fam.literals, s)
			return nil
		default:
			return fmt.Errorf("unexpected operator %v", e.Op)
		}
	case *ast.CallExpr:
		sel, ok := e.Fun.(*ast.SelectorExpr)
		if !ok || len(e.Args) != 2 {
			return fmt.Errorf("unexpected call %v", expr)
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || pkg.Name != "strings" {
			return fmt.Errorf("unexpected call target %v", sel.X)
		}
		arg0, ok := e.Args[0].(*ast.Ident)
		if !ok || arg0.Name != "key" {
			return fmt.Errorf("first argument of strings.%s is not key", sel.Sel.Name)
		}
		lit, ok := e.Args[1].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return fmt.Errorf("second argument of strings.%s is not a string literal", sel.Sel.Name)
		}
		s, err := strconv.Unquote(lit.Value)
		if err != nil {
			return err
		}
		switch sel.Sel.Name {
		case "HasPrefix":
			fam.prefixes = append(fam.prefixes, s)
		case "Contains":
			fam.contains = append(fam.contains, s)
		case "HasSuffix":
			fam.hasSuffix = append(fam.hasSuffix, s)
		default:
			return fmt.Errorf("unexpected strings.%s", sel.Sel.Name)
		}
		return nil
	default:
		return fmt.Errorf("unexpected expression %T", expr)
	}
}

// configKeyRow is one representative key of a family, followed from a
// config file to the family's terminal point. fileStateDir rows let the
// file's state_dir flow through resolveRuntime with no --state-dir flag to
// mask a dropped file key.
type configKeyRow struct {
	key          string
	fileStateDir bool
	lines        []string
	check        func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config)
}

// TestConfigKeysReachTheirTerminals follows one row per key family from
// the config file through resolveRuntime/LoadConfigFile and engineConfig
// to the family's real terminal: engine.Config for engine-backed keys,
// lifecycle.Config for notify/idle_minutes and the legacy messaging
// warnings, and the runner-side resolvers for
// tools./permission./read_scope./env. A newly accepted case clause fails
// here until it has a row.
func TestConfigKeysReachTheirTerminals(t *testing.T) {
	fams := deriveKeyFamilies(t)

	tokenDir := t.TempDir()
	writeToken := func(name, value string) string {
		t.Helper()
		p := filepath.Join(tokenDir, name)
		if err := os.WriteFile(p, []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	readTok := writeToken("read-token", "read-token-1a2b")
	writeTok := writeToken("write-token", "write-token-3c4d")
	roleTok := writeToken("role-token", "role-token-5e6f")
	envTok := writeToken("env-token", "env-token-9f8e")
	snapDir := t.TempDir()

	rows := []configKeyRow{
		{
			key: "state_dir", fileStateDir: true,
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if rt.file.StateDir != state {
					t.Errorf("FileConfig.StateDir = %q, want the file's %q", rt.file.StateDir, state)
				}
				if rt.stateDir != state {
					t.Errorf("resolveRuntime kept state dir %q, want the file's %q", rt.stateDir, state)
				}
			},
		},
		{
			key: "idle_minutes", lines: []string{"idle_minutes = 7.5"},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if rt.file.IdleMinutes != 7.5 {
					t.Errorf("FileConfig.IdleMinutes = %v, want 7.5", rt.file.IdleMinutes)
				}
				idle := time.Duration(rt.file.IdleMinutes * float64(time.Minute))
				if got := engineConfig(rt, idle).Idle; got != idle {
					t.Errorf("engineConfig Idle = %v, want the file's %v", got, idle)
				}
			},
		},
		{
			key: "notify", lines: []string{"notify = none"},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if lc.Notify != notify.ModeNone {
					t.Errorf("lifecycle.Config.Notify = %q, want none", lc.Notify)
				}
				if name := notify.NameOf(notify.Resolve(lc.Notify)); name != notify.ModeNone {
					t.Errorf("notify.Resolve(%q) = %s, want none", lc.Notify, name)
				}
			},
		},
		{
			key: "notify.webhook", lines: []string{"notify.webhook = https://ntfy.example.invalid/brigada"},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if lc.NotifyWebhook != "https://ntfy.example.invalid/brigada" {
					t.Errorf("lifecycle.Config.NotifyWebhook = %q, want the file's URL", lc.NotifyWebhook)
				}
			},
		},
		{
			key: "messaging.matrix", lines: []string{
				"messaging.matrix = off",
				"messaging.matrix.homeserver = https://chat.example.invalid",
				"messaging.matrix.registration_token = reg-token",
				"messaging.matrix.appservice = on",
				"messaging.matrix.token.@eng:chat.example.invalid = account-token",
				"messaging.webhook = off",
				"messaging.webhook.url = https://relay.example.invalid/brigada",
				"messaging.webhook.secret = a-secret",
				"messaging.webhook.listen = 127.0.0.1:8787",
				"messaging.webhook.identity.alice = acme/product",
			},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if len(rt.file.Warnings) != 10 {
					t.Fatalf("FileConfig.Warnings = %v, want one per legacy messaging key", rt.file.Warnings)
				}
				if !slices.Equal(lc.Warnings, rt.file.Warnings) {
					t.Errorf("lifecycle.Config.Warnings = %v, want the file's warnings", lc.Warnings)
				}
				for _, w := range rt.file.Warnings {
					if strings.Contains(w, "a-secret") || strings.Contains(w, "account-token") || strings.Contains(w, "reg-token") {
						t.Errorf("legacy messaging warning quotes a secret: %s", w)
					}
				}
			},
		},
		{
			key: "snapshot_dir", lines: []string{"snapshot_dir = " + snapDir},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if lc.SnapshotDir != snapDir {
					t.Errorf("lifecycle.Config.SnapshotDir = %q, want %q", lc.SnapshotDir, snapDir)
				}
				if ec.SnapshotDir != snapDir {
					t.Errorf("engine.Config.SnapshotDir = %q, want %q", ec.SnapshotDir, snapDir)
				}
			},
		},
		{
			key: "retention_days", lines: []string{"retention_days = 9"},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				want := 9 * 24 * time.Hour
				if lc.Retention != want {
					t.Errorf("lifecycle.Config.Retention = %v, want %v", lc.Retention, want)
				}
				if ec.Retention != want {
					t.Errorf("engine.Config.Retention = %v, want %v", ec.Retention, want)
				}
			},
		},
		{
			key: "headroom", lines: []string{"headroom = false"},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if !rt.file.Caps.NoHeadroom {
					t.Error("headroom = false did not invert into FileConfig.Caps.NoHeadroom")
				}
				if !lc.Caps.NoHeadroom {
					t.Error("headroom = false did not reach lifecycle.Config.Caps.NoHeadroom")
				}
				if !ec.Caps.NoHeadroom {
					t.Error("headroom = false did not reach engine.Config.Caps.NoHeadroom")
				}
			},
		},
		{
			key: "default_reviewer", lines: []string{"default_reviewer = claude"},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if lc.DefaultReviewer != "claude" {
					t.Errorf("lifecycle.Config.DefaultReviewer = %q, want claude", lc.DefaultReviewer)
				}
				if ec.DefaultReviewer != "claude" {
					t.Errorf("engine.Config.DefaultReviewer = %q, want claude", ec.DefaultReviewer)
				}
			},
		},
		{
			key: "task_auto_retry", lines: []string{"task_auto_retry = false"},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if lc.TaskAutoRetry == nil || *lc.TaskAutoRetry {
					t.Errorf("lifecycle.Config.TaskAutoRetry = %v, want a pointer to false", lc.TaskAutoRetry)
				}
				if ec.TaskAutoRetry == nil || *ec.TaskAutoRetry {
					t.Errorf("engine.Config.TaskAutoRetry = %v, want a pointer to false", ec.TaskAutoRetry)
				}
			},
		},
		{
			key: "foreman_wakes_per_day", lines: []string{"foreman_wakes_per_day = 7"},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if lc.ForemanWakeBudget != 7 {
					t.Errorf("lifecycle.Config.ForemanWakeBudget = %d, want 7", lc.ForemanWakeBudget)
				}
				if ec.ForemanWakeBudget != 7 {
					t.Errorf("engine.Config.ForemanWakeBudget = %d, want 7", ec.ForemanWakeBudget)
				}
			},
		},
		{
			key: "rounds.fix", lines: []string{"rounds.fix = 0", "rounds.review = 5", "rounds.restart = 0"},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if lc.Rounds.Fix == nil || *lc.Rounds.Fix != 0 || lc.Rounds.Review == nil || *lc.Rounds.Review != 5 || lc.Rounds.Restart == nil || *lc.Rounds.Restart != 0 {
					t.Errorf("lifecycle.Config.Rounds did not keep the file's keys: %+v", lc.Rounds)
				}
				if ec.ExactRoundCaps == nil {
					t.Fatal("rounds.* did not reach engine.Config.ExactRoundCaps")
				}
				if want := (engine.RoundCaps{Fix: 0, Review: 5, Restart: 0}); *ec.ExactRoundCaps != want {
					t.Errorf("engine.Config.ExactRoundCaps = %+v, want %+v", *ec.ExactRoundCaps, want)
				}
			},
		},
		{
			key: "time_cap_minutes.work", lines: []string{"time_cap_minutes.work = 11"},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if lc.TimeCaps.Work == nil || *lc.TimeCaps.Work != 11 {
					t.Errorf("lifecycle.Config.TimeCaps.Work = %v, want 11", lc.TimeCaps.Work)
				}
				if ec.ClassCaps[engine.KindWork] != 11*time.Minute {
					t.Errorf("engine.Config.ClassCaps[work] = %v, want 11m", ec.ClassCaps[engine.KindWork])
				}
				if ec.HardCaps[engine.KindWork] != 16*time.Minute {
					t.Errorf("engine.Config.HardCaps[work] = %v, want the class cap plus the 5m margin, 16m", ec.HardCaps[engine.KindWork])
				}
				for kind, cc := range runner.DefaultClassCaps() {
					if kind == "work" || cc.TimeCap <= 0 {
						continue
					}
					if ec.ClassCaps[engine.Kind(kind)] != cc.TimeCap {
						t.Errorf("engine.Config.ClassCaps[%s] = %v, want the runner default %v", kind, ec.ClassCaps[engine.Kind(kind)], cc.TimeCap)
					}
				}
			},
		},
		{
			key: "review.tier", lines: []string{"review.tier = same"},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if lc.Review.Tier != engine.ReviewTierSame {
					t.Errorf("lifecycle.Config.Review.Tier = %q, want same", lc.Review.Tier)
				}
				if ec.Review.Tier != engine.ReviewTierSame {
					t.Errorf("engine.Config.Review.Tier = %q, want same", ec.Review.Tier)
				}
			},
		},
		{
			key: "review.effort", lines: []string{"review.effort = high"},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if lc.Review.Effort != "high" {
					t.Errorf("lifecycle.Config.Review.Effort = %q, want high", lc.Review.Effort)
				}
				if ec.Review.Effort != "high" {
					t.Errorf("engine.Config.Review.Effort = %q, want high", ec.Review.Effort)
				}
			},
		},
		{
			key: "review.family", lines: []string{"review.family = require"},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if lc.Review.Family != engine.ReviewFamilyRequire {
					t.Errorf("lifecycle.Config.Review.Family = %q, want require", lc.Review.Family)
				}
				if ec.Review.Family != engine.ReviewFamilyRequire {
					t.Errorf("engine.Config.Review.Family = %q, want require", ec.Review.Family)
				}
			},
		},
		{
			key: "caps.global", lines: []string{
				"caps.global = 4",
				"caps.plan = 2",
				"caps.runner = 1",
				"caps.account.claude = 3",
				"caps.model.opus = 2",
				"cost.claude/opus = 5",
				"tier.codex/gpt-5 = heavy",
			},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				checkCapsLimits(t, "lifecycle.Config.Caps", lc.Caps)
				checkCapsLimits(t, "engine.Config.Caps", ec.Caps)
			},
		},
		{
			key: "tools.claude/opus", lines: []string{"tools.claude/opus = Read+Grep"},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				tools := rt.file.Tools["claude/opus"]
				if !slices.Equal(tools, []string{"Read", "Grep"}) {
					t.Errorf("FileConfig.Tools[claude/opus] = %v, want [Read Grep]", tools)
				}
				alias := adapter.ToolsAliasPermission(tools)
				if rt.file.Permission["claude/opus"] != alias {
					t.Errorf("the deprecated tools alias did not merge into Permission: %q, want %q", rt.file.Permission["claude/opus"], alias)
				}
				if len(rt.file.Warnings) == 0 || !strings.Contains(rt.file.Warnings[0], "tools.claude/opus") {
					t.Errorf("FileConfig.Warnings = %v, want one naming tools.claude/opus", rt.file.Warnings)
				}
				if got := rt.file.AgentPermission("claude", "opus"); got != alias {
					t.Errorf("AgentPermission = %q, want %q", got, alias)
				}
				if got := lifecycle.ResolvePermission("claude", "", nil, alias); got != alias {
					t.Errorf("ResolvePermission with the file value = %q, want %q", got, alias)
				}
				if got := lifecycle.ResolvePermission("claude", "plan", nil, alias); got != "plan" {
					t.Errorf("ResolvePermission with an explicit permission = %q, want plan", got)
				}
				if got := lifecycle.ResolvePermission("claude", "", []string{"Grep"}, alias); got != "Grep" {
					t.Errorf("ResolvePermission with a tools scope = %q, want Grep", got)
				}
			},
		},
		{
			key: "permission.claude/opus", lines: []string{"permission.claude/opus = plan"},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if rt.file.Permission["claude/opus"] != "plan" {
					t.Errorf("FileConfig.Permission[claude/opus] = %q, want plan", rt.file.Permission["claude/opus"])
				}
				if got := rt.file.AgentPermission("claude", "opus"); got != "plan" {
					t.Errorf("AgentPermission = %q, want plan", got)
				}
				if got := lifecycle.ResolvePermission("claude", "", nil, "plan"); got != "plan" {
					t.Errorf("ResolvePermission with the file value = %q, want plan", got)
				}
				if got := lifecycle.ResolvePermission("claude", "", nil, ""); got != adapter.DefaultPermission("claude") {
					t.Errorf("ResolvePermission with no file value = %q, want the harness default %q", got, adapter.DefaultPermission("claude"))
				}
			},
		},
		{
			key: "read_scope.claude/opus", lines: []string{"read_scope.claude/opus = false"},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if on, ok := rt.file.ReadScope["claude/opus"]; !ok || on {
					t.Errorf("FileConfig.ReadScope[claude/opus] = %v, %v; want false, true", on, ok)
				}
				if rt.file.AgentReadScope("claude", "opus") {
					t.Error("AgentReadScope(claude, opus) = true, want the file's false")
				}
				if !rt.file.AgentReadScope("claude", "sonnet") {
					t.Error("AgentReadScope of an unnamed pair = false, want the default true")
				}
			},
		},
		{
			key: "env.claude.ANTHROPIC_API_KEY", lines: []string{"env.claude.ANTHROPIC_API_KEY = file:" + envTok},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if got := rt.file.Env["claude"]["ANTHROPIC_API_KEY"]; got != "file:"+envTok {
					t.Errorf("FileConfig.Env[claude][ANTHROPIC_API_KEY] = %q, want the file reference", got)
				}
				got, err := lifecycle.ResolveHarnessEnv(rt.file.Env, []string{"claude"}, nil)
				if err != nil {
					t.Fatalf("ResolveHarnessEnv: %v", err)
				}
				if want := []string{"ANTHROPIC_API_KEY=env-token-9f8e"}; !slices.Equal(got["claude"], want) {
					t.Errorf("ResolveHarnessEnv[claude] = %v, want %v", got["claude"], want)
				}
			},
		},
		{
			key: "tracker.forge.example.invalid.token", lines: []string{"tracker.forge.example.invalid.token = file:" + readTok},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if tok, ok, err := ec.TrackerToken("forge.example.invalid"); tok != "read-token-1a2b" || !ok || err != nil {
					t.Errorf("TrackerToken = %q, %v, %v; want the file's token", tok, ok, err)
				}
				if _, ok, _ := ec.TrackerToken("other.example.invalid"); ok {
					t.Error("TrackerToken of an unconfigured host reports a token")
				}
			},
		},
		{
			key: "tracker.forge.example.invalid.write_token", lines: []string{"tracker.forge.example.invalid.write_token = file:" + writeTok},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if tok, ok, err := lifecycle.ResolveTrackerWriteToken(lc.TrackerWriteTokens, "forge.example.invalid", nil); tok != "write-token-3c4d" || !ok || err != nil {
					t.Errorf("ResolveTrackerWriteToken = %q, %v, %v; want the file's token", tok, ok, err)
				}
				if _, ok, _ := lifecycle.ResolveTrackerWriteToken(lc.TrackerWriteTokens, "other.example.invalid", nil); ok {
					t.Error("ResolveTrackerWriteToken of an unconfigured host reports a token")
				}
			},
		},
		{
			key: "tracker.forge.example.invalid.write_token.alice", lines: []string{"tracker.forge.example.invalid.write_token.alice = file:" + roleTok},
			check: func(t *testing.T, state string, rt *runtime, lc lifecycle.Config, ec engine.Config) {
				if tok, ok, err := lifecycle.ResolveTrackerRoleWriteToken(lc.TrackerRoleWriteTokens, "forge.example.invalid", "alice", nil); tok != "role-token-5e6f" || !ok || err != nil {
					t.Errorf("ResolveTrackerRoleWriteToken = %q, %v, %v; want the file's token", tok, ok, err)
				}
				if _, ok, _ := lifecycle.ResolveTrackerRoleWriteToken(lc.TrackerRoleWriteTokens, "forge.example.invalid", "bob", nil); ok {
					t.Error("ResolveTrackerRoleWriteToken of another login reports a token")
				}
			},
		},
	}

	covered := make([]bool, len(fams))
	for _, row := range rows {
		i := projectKey(fams, row.key)
		if i < 0 {
			t.Errorf("row key %q matches no loadConfigFile clause", row.key)
			continue
		}
		covered[i] = true
	}
	for i, f := range fams {
		if !covered[i] {
			t.Errorf("key family %q has no table row; a newly accepted clause needs one", f.name())
		}
	}

	for _, row := range rows {
		t.Run(strings.ReplaceAll(row.key, "/", "_"), func(t *testing.T) {
			state := testsupport.ShortStateDir(t)
			cfgPath := filepath.Join(t.TempDir(), "config")
			lines := row.lines
			if row.fileStateDir {
				lines = append([]string{"state_dir = " + state}, lines...)
			}
			if err := os.WriteFile(cfgPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			flags := []string{"--config", cfgPath}
			if !row.fileStateDir {
				flags = append(flags, "--state-dir", state)
			}
			fs := newFlagSet("engine", "brigada engine", "")
			common := addCommon(fs)
			if code, stop := common.parse(io.Discard, io.Discard, flags); stop {
				t.Fatalf("parse: %d", code)
			}
			rt, code := resolveRuntime(common, io.Discard)
			if code != 0 {
				t.Fatalf("resolveRuntime: %d", code)
			}
			if row.fileStateDir && rt.stateDir != state {
				t.Fatalf("resolveRuntime kept state dir %q, want the file's %q", rt.stateDir, state)
			}
			lc := engineConfig(rt, 7*time.Minute)
			ec := lc.EngineConfig(rt.stateDir)
			if lc.StateDir != rt.stateDir {
				t.Errorf("engineConfig dropped StateDir: %q, want %q", lc.StateDir, rt.stateDir)
			}
			if lc.Idle != 7*time.Minute {
				t.Errorf("engineConfig dropped the Idle passthrough: %v, want 7m", lc.Idle)
			}
			if ec.StateDir != rt.stateDir {
				t.Errorf("EngineConfig dropped StateDir: %q, want %q", ec.StateDir, rt.stateDir)
			}
			row.check(t, state, rt, lc, ec)
		})
	}
}

func checkCapsLimits(t *testing.T, name string, l caps.Limits) {
	t.Helper()
	if l.Global == nil || *l.Global != 4 {
		t.Errorf("%s.Global = %v, want 4", name, l.Global)
	}
	if l.Plan == nil || *l.Plan != 2 {
		t.Errorf("%s.Plan = %v, want 2", name, l.Plan)
	}
	if l.Runner == nil || *l.Runner != 1 {
		t.Errorf("%s.Runner = %v, want 1", name, l.Runner)
	}
	if l.Account["claude"] != 3 {
		t.Errorf("%s.Account[claude] = %d, want 3", name, l.Account["claude"])
	}
	if l.Model["opus"] != 2 {
		t.Errorf("%s.Model[opus] = %d, want 2", name, l.Model["opus"])
	}
	if l.Cost["claude/opus"] != 5 {
		t.Errorf("%s.Cost[claude/opus] = %d, want 5", name, l.Cost["claude/opus"])
	}
	if l.Tier["codex/gpt-5"] != "heavy" {
		t.Errorf("%s.Tier[codex/gpt-5] = %q, want heavy", name, l.Tier["codex/gpt-5"])
	}
}

// TestConfigKeyRefusalCoversFamilies cross-checks the derived family set
// against the unknown-key refusal by projection: every family's literal,
// prefix or qualifier occurs in the refusal text, and every dotted key
// token of its 'want ...' enumeration matches a family by literal or
// prefix.
func TestConfigKeyRefusalCoversFamilies(t *testing.T) {
	fams := deriveKeyFamilies(t)
	p := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(p, []byte("no_such_key = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := lifecycle.LoadConfigFile(p)
	if err == nil {
		t.Fatal("an unknown key was accepted")
	}
	msg := err.Error()
	i := strings.Index(msg, "; want ")
	if i < 0 {
		t.Fatalf("the unknown-key refusal %q has no want list", msg)
	}
	want := msg[i+len("; want "):]
	for _, f := range fams {
		for _, s := range slices.Concat(f.literals, f.prefixes, f.contains, f.hasSuffix) {
			if !strings.Contains(want, s) {
				t.Errorf("family %q: %q does not occur in the unknown-key refusal", f.name(), s)
			}
		}
	}
	for _, item := range strings.Split(want, ",") {
		item = strings.TrimSpace(item)
		item = strings.TrimPrefix(item, "a ")
		item = strings.TrimPrefix(item, "an ")
		for _, word := range strings.Fields(item) {
			if !strings.Contains(word, ".") {
				continue
			}
			ok := false
			for _, f := range fams {
				if f.matchesByLiteralOrPrefix(word) {
					ok = true
					break
				}
			}
			if !ok {
				t.Errorf("the refusal names %q, which matches no loadConfigFile clause", word)
			}
		}
	}
}
