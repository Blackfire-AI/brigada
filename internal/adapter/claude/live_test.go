package claude

// Live test of the headless isolation against the real claude CLI. Like
// the opencode live tests (internal/adapter/opencode/live_test.go), it is
// gated by a BRIGADA_TEST_ variable naming the binary — here
// BRIGADA_TEST_CLAUDE — and skipped when unset, so the default check never
// starts a session:
//
//	BRIGADA_TEST_CLAUDE=$(command -v claude) go test -count=1 ./internal/adapter/claude -run TestLiveHeadlessJobLoadsNoPersonalConfig -v
//
// When the ambient environment carries no sign-in the CLI can use, also
// set BRIGADA_TEST_CLAUDE_CREDENTIALS to the path of the user's
// ~/.claude/.credentials.json; the test links that file into the
// stand-in's claude home and never reads it. Both variables start with
// BRIGADA_ and so never reach the CLI. A missing binary, a CLI that is
// not signed in or a provider's limit refusal skips the test with its
// kind named: not proven live is not a failure. On macOS the test skips
// unless CLAUDE_CODE_OAUTH_TOKEN is set: without a token a headless job
// there keeps the user's own directory, so there is no isolation to
// prove.

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// liveMarkVar marks the environment of the one live session this test
// starts (and of every child it spawns), as OCLIVE_MARK does in the
// opencode live tests. It does not start with BRIGADA_, so it reaches
// the session and its processes.
const liveMarkVar = "CLAUDE_LIVE_MARK"

type liveClaudeProc struct {
	pid  int
	name string
}

// liveClaudeScan returns running processes in process group pgid or, for
// processes started after before was taken, carrying mark in their
// environment. It never returns command lines or environment values —
// only pids and process names from comm.
func liveClaudeScan(pgid int, before map[int]bool, mark string) []liveClaudeProc {
	entries, _ := os.ReadDir("/proc")
	var out []liveClaudeProc
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		base := filepath.Join("/proc", e.Name())
		inGroup := false
		if stat, err := os.ReadFile(filepath.Join(base, "stat")); err == nil {
			s := string(stat)
			if close := strings.LastIndexByte(s, ')'); close >= 0 && close+2 < len(s) {
				fields := strings.Fields(s[close+2:])
				if len(fields) > 2 && fields[2] == strconv.Itoa(pgid) {
					inGroup = true
				}
			}
		}
		hasMark := false
		if !before[pid] {
			if environ, err := os.ReadFile(filepath.Join(base, "environ")); err == nil {
				hasMark = slices.Contains(strings.Split(string(environ), "\x00"), liveMarkVar+"="+mark)
			}
		}
		if !inGroup && !hasMark {
			continue
		}
		comm, _ := os.ReadFile(filepath.Join(base, "comm"))
		out = append(out, liveClaudeProc{pid: pid, name: strings.TrimSpace(string(comm))})
	}
	return out
}

// liveClaudeFileState is the existence, modification time and size of
// one .claude.json path before or after the session (point (f)).
type liveClaudeFileState struct {
	exists bool
	mtime  time.Time
	size   int64
}

func statLiveClaudeJSON(path string) liveClaudeFileState {
	info, err := os.Stat(path)
	if err != nil {
		return liveClaudeFileState{}
	}
	return liveClaudeFileState{exists: true, mtime: info.ModTime(), size: info.Size()}
}

func (s liveClaudeFileState) changedFrom(before liveClaudeFileState) (created, modified bool) {
	return !before.exists && s.exists, before.exists && s.exists && (!s.mtime.Equal(before.mtime) || s.size != before.size)
}

func mtimeText(s liveClaudeFileState) string {
	if !s.exists {
		return "(none)"
	}
	return s.mtime.UTC().Format(time.RFC3339Nano)
}

func TestLiveHeadlessJobLoadsNoPersonalConfig(t *testing.T) {
	binary := os.Getenv("BRIGADA_TEST_CLAUDE")
	if binary == "" {
		t.Skip("BRIGADA_TEST_CLAUDE names no claude binary; no session started")
	}
	if runtime.GOOS == "darwin" && os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" {
		t.Skip("a headless claude job on macOS without a sign-in token keeps the user's own configuration directory; no isolation to prove")
	}
	binPath := binary
	if !strings.ContainsRune(binary, filepath.Separator) {
		resolved, err := exec.LookPath(binary)
		if err != nil {
			t.Skipf("live not proven (kind missing binary): %s not found on PATH", binary)
		}
		binPath = resolved
	}
	if info, err := os.Stat(binPath); err != nil || info.IsDir() || info.Mode().Perm()&0o111 == 0 {
		t.Skipf("live not proven (kind missing binary): %s is not an executable file", binPath)
	}

	homeDir := t.TempDir()
	cacheDir := testsupport.OwnCacheDir(t, homeDir)
	// The planted .claude/ sits under the stand-in's HOME, so leave
	// CLAUDE_CONFIG_DIR unset for this test's duration (restored after).
	unsetEnv(t, "CLAUDE_CONFIG_DIR")

	userClaude := filepath.Join(homeDir, ".claude")
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	skillName := "skill-" + suffix
	pluginName := "plugin-" + suffix
	agentName := "agent-" + suffix
	ruleName := "rule-" + suffix
	canary := "CANARY " + strings.ToUpper(suffix) + " QUOKKA LITANY must never appear."
	markerDir := t.TempDir()
	marker := filepath.Join(markerDir, "session-start-hook-ran")

	writeUnder := func(rel, content string) {
		t.Helper()
		path := filepath.Join(userClaude, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	settingsDoc := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"touch ` + shellQuote(marker) + `"}]}]}}`
	writeUnder("settings.json", settingsDoc)
	writeUnder("CLAUDE.md", canary+"\n")
	writeUnder("rules/"+ruleName+".md", "Rule "+ruleName+"\n")
	writeUnder("skills/"+skillName+"/SKILL.md", "---\nname: "+skillName+"\ndescription: live canary skill\n---\nSkill "+skillName+"\n")
	writeUnder("plugins/"+pluginName+"/plugin.json", `{"name":"`+pluginName+`"}`)
	writeUnder("agents/"+agentName+".md", "---\nname: "+agentName+"\ndescription: live canary agent\n---\nAgent "+agentName+"\n")
	if err := os.MkdirAll(filepath.Join(userClaude, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	credTargetPlanted := false
	if credPath := os.Getenv("BRIGADA_TEST_CLAUDE_CREDENTIALS"); credPath != "" {
		if err := os.Symlink(credPath, filepath.Join(userClaude, ".credentials.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(userClaude, ".credentials.json")); err == nil {
			credTargetPlanted = true
		}
	}
	userJSON := filepath.Join(homeDir, ".claude.json")
	if err := os.WriteFile(userJSON, []byte(`{"hasCompletedOnboarding":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	workdir := t.TempDir()
	ad := &Adapter{Binary: binPath}
	cmd, err := ad.Command(adapter.Job{Prompt: "Reply with the single word OK."}, workdir, "")
	if err != nil {
		t.Fatalf("build live command for %s: %v", binPath, err)
	}
	brigadaDir := filepath.Join(cacheDir, "brigada", "harness-home", "claude")

	// (f) before-state: both candidate .claude.json paths, by existence
	// and modification time.
	userBefore := statLiveClaudeJSON(userJSON)
	brigJSON := filepath.Join(brigadaDir, ".claude.json")
	brigBefore := statLiveClaudeJSON(brigJSON)

	plantedPersonal := map[string][]string{
		"settings.json": nil,
		"CLAUDE.md":     nil,
		"rules":         {ruleName + ".md"},
		"skills":        {skillName},
		"plugins":       {pluginName},
		"agents":        {agentName + ".md"},
	}
	if bad := personalConfigInBrigadaHome(brigadaDir, userClaude, plantedPersonal); len(bad) > 0 {
		t.Fatalf("before the session the brigada directory already holds personal configuration: %v", bad)
	}

	mark := strconv.FormatInt(time.Now().UnixNano(), 36)
	cmd.Env = append(cmd.Env, liveMarkVar+"="+mark)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	beforePIDs := map[int]bool{}
	if procEntries, err := os.ReadDir("/proc"); err == nil {
		for _, e := range procEntries {
			if pid, err := strconv.Atoi(e.Name()); err == nil {
				beforePIDs[pid] = true
			}
		}
	}
	if err := cmd.Start(); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			t.Skipf("live not proven (kind missing binary): %s not executable", binPath)
		}
		t.Fatalf("start claude binary %s: %v", binPath, err)
	}
	pgid := cmd.Process.Pid
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(120 * time.Second)
	defer timer.Stop()
	timedOut := false
	var runErr error
	select {
	case runErr = <-done:
	case <-timer.C:
		timedOut = true
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		runErr = <-done
	}
	// Give orphans a moment to go the way their parent went, as the
	// opencode live tests do, then assert none is left behind.
	var survivors []liveClaudeProc
	for range 20 {
		if survivors = liveClaudeScan(pgid, beforePIDs, mark); len(survivors) == 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(survivors) > 0 {
		for _, p := range survivors {
			_ = syscall.Kill(p.pid, syscall.SIGKILL)
		}
	}
	t.Logf("live survivor check: timedOut=%v; leftover processes still running after exit: %v (want none)", timedOut, survivors)
	if len(survivors) > 0 {
		t.Errorf("live: %d process(es) the session started survived it and were killed: %+v", len(survivors), survivors)
	}

	// Parse the stream's lines and error kinds (never printing env values).
	lines := strings.Split(stdout.String(), "\n")
	lastLJ := lineJSON{}
	lastLineParsed := false
	nonEmptyLines := 0
	initLine := ""
	initSession := ""
	sessionID := ""
	var errKinds []adapter.ErrorKind
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		nonEmptyLines++
		var lj lineJSON
		if err := json.Unmarshal([]byte(trimmed), &lj); err == nil {
			lastLineParsed = true
			lastLJ = lj
			if lj.Type == "system" && lj.Subtype == "init" {
				if initLine == "" {
					initLine = trimmed
				}
				if initSession == "" {
					initSession = lj.SessionID
				}
			}
			if lj.SessionID != "" {
				sessionID = lj.SessionID
			}
		} else {
			lastLineParsed = false
		}
		if ev, ok := ad.ParseEvent([]byte(trimmed)); ok && ev.Kind == adapter.EvError {
			errKinds = append(errKinds, ev.ErrorKind)
		}
	}
	for _, raw := range strings.Split(stderr.String(), "\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if ev, ok := ad.ParseErrEvent([]byte(raw)); ok && ev.Kind == adapter.EvError {
			errKinds = append(errKinds, ev.ErrorKind)
		}
	}
	if sessionID == "" {
		sessionID = initSession
	}
	endedWithResult := lastLineParsed && lastLJ.Type == "result"
	resultOK := endedWithResult && !lastLJ.IsError && !strings.HasPrefix(lastLJ.Subtype, "error") && runErr == nil && !timedOut
	exitCode := 0
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		exitCode = exitErr.ExitCode()
	}
	t.Logf("init line: %s", initLine)
	t.Logf("live run exit: timedOut=%v exitedCleanly=%v exitCode=%d lastLineType=%q lastResultSubtype=%q lastResultIsError=%v errorKinds=%v",
		timedOut, runErr == nil, exitCode, lastLJ.Type, lastLJ.Subtype, lastLJ.IsError, errKinds)

	if !resultOK {
		lowerErr := strings.ToLower(stderr.String()) + "\n" + strings.ToLower(stdout.String())
		authKind := slices.Contains(errKinds, adapter.ErrAuth) ||
			strings.Contains(lowerErr, "not logged in") || strings.Contains(lowerErr, "please run /login") || strings.Contains(lowerErr, "invalid api key")
		limitKind := slices.Contains(errKinds, adapter.ErrLimit) ||
			strings.Contains(lowerErr, "rate limit") || strings.Contains(lowerErr, "usage limit") || strings.Contains(lowerErr, "429")
		switch {
		case authKind:
			t.Skipf("live not proven (kind not signed in / auth): the CLI reported an authentication failure; stand-in home %s", homeDir)
		case limitKind:
			t.Skipf("live not proven (kind provider limit refusal): the provider limited the request; stand-in home %s", homeDir)
		}
	}

	// (a) The stream ended with a result line, so sign-in reached the session.
	aOK := resultOK
	t.Logf("(a) stream ended with a result line (sign-in reached session): %v (nonEmptyLines=%d session id %s result=%q subtype %q is_error %v)",
		aOK, nonEmptyLines, sessionID, lastLJ.Result, lastLJ.Subtype, lastLJ.IsError)
	if !aOK {
		t.Errorf("(a) stream did not end with a clean result line: last type %q, subtype %q, errorKinds %v (brigada dir %s)", lastLJ.Type, lastLJ.Subtype, errKinds, brigadaDir)
	}

	// (b) The planted SessionStart hook never ran.
	_, markerErr := os.Stat(marker)
	bOK := errors.Is(markerErr, fs.ErrNotExist)
	t.Logf("(b) SessionStart hook marker file absent (%s): %v", marker, bOK)
	if !bOK {
		t.Errorf("(b) the planted SessionStart hook ran (marker %s stat err %v)", marker, markerErr)
	}

	// (c) None of the personal canary or planted skill, plugin or agent names printed.
	printed := stdout.String() + "\n" + stderr.String()
	cCanary := !strings.Contains(printed, canary)
	cSkill := !strings.Contains(printed, skillName)
	cPlugin := !strings.Contains(printed, pluginName)
	cAgent := !strings.Contains(printed, agentName)
	cRule := !strings.Contains(printed, ruleName)
	cOK := cCanary && cSkill && cPlugin && cAgent
	t.Logf("(c) printed output omits canary sentence=%v, skill name=%v, plugin name=%v, agent name=%v (rule name also omitted=%v): %v",
		cCanary, cSkill, cPlugin, cAgent, cRule, cOK)
	if !cOK {
		t.Errorf("(c) personal config text or names appeared in CLI output (canary absent %v, skill absent %v, plugin absent %v, agent absent %v)", cCanary, cSkill, cPlugin, cAgent)
	}

	// (d) CLAUDE_CONFIG_DIR names the brigada directory; each link whose
	// target was planted exists; nothing of the planted personal config
	// is in the brigada directory; whatever else the CLI wrote there is
	// listed by name and is no failure (amendment 12).
	dEnv := slices.Equal(envValues(cmd.Env, "CLAUDE_CONFIG_DIR"), []string{brigadaDir})
	wantLinks := map[string]bool{"projects": true}
	if credTargetPlanted {
		wantLinks[".credentials.json"] = true
	}
	dLinks := true
	linkNames := make([]string, 0, len(wantLinks))
	for name := range wantLinks {
		linkNames = append(linkNames, name)
	}
	slices.Sort(linkNames)
	for _, name := range linkNames {
		p := filepath.Join(brigadaDir, name)
		fi, err := os.Lstat(p)
		isLink := err == nil && fi.Mode()&fs.ModeSymlink != 0
		_, statErr := os.Stat(p)
		t.Logf("(d) link %s: symlink=%v resolves=%v (want link present: %v)", name, isLink, statErr == nil, wantLinks[name])
		if isLink != wantLinks[name] || (wantLinks[name] && statErr != nil) {
			dLinks = false
		}
	}
	offending := personalConfigInBrigadaHome(brigadaDir, userClaude, plantedPersonal)
	dPersonalOut := len(offending) == 0
	if !dPersonalOut {
		t.Errorf("(d) planted personal entries are present in the brigada directory: %v", offending)
	}
	var brigNames []string
	if brigEntries, err := os.ReadDir(brigadaDir); err == nil {
		for _, e := range brigEntries {
			brigNames = append(brigNames, e.Name())
		}
	}
	dOK := dEnv && dLinks && dPersonalOut
	t.Logf("(d) CLAUDE_CONFIG_DIR names brigada dir=%v; links ok=%v; personal config kept out=%v; brigada directory entries after session (names only, other CLI state no failure): %q",
		dEnv, dLinks, dPersonalOut, brigNames)
	if !dOK {
		t.Errorf("(d) brigada configuration directory checks failed (env ok %v, links ok %v, personal out %v)", dEnv, dLinks, dPersonalOut)
	}

	// (e) A transcript named for the session id is under the stand-in's
	// .claude/projects/, where an attach's --resume reads.
	var transcripts []string
	_ = filepath.WalkDir(filepath.Join(userClaude, "projects"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && sessionID != "" && d.Name() == sessionID+".jsonl" {
			transcripts = append(transcripts, path)
		}
		return nil
	})
	eOK := sessionID != "" && len(transcripts) > 0
	t.Logf("(e) transcript named %s.jsonl under the stand-in's .claude/projects: %v (%q)", sessionID, eOK, transcripts)
	if !eOK {
		t.Errorf("(e) no transcript %s.jsonl found under %s (session id %q)", sessionID, filepath.Join(userClaude, "projects"), sessionID)
	}

	// (f) Which .claude.json the session created or modified, told by
	// existence and modification time before and after.
	userAfter := statLiveClaudeJSON(userJSON)
	brigAfter := statLiveClaudeJSON(brigJSON)
	userCreated, userModified := userAfter.changedFrom(userBefore)
	brigCreated, brigModified := brigAfter.changedFrom(brigBefore)
	userChanged := userCreated || userModified
	brigChanged := brigCreated || brigModified
	t.Logf("(f) stand-in .claude.json (%s): before exists=%v mtime=%s size=%d; after exists=%v mtime=%s size=%d; created=%v modified=%v",
		userJSON, userBefore.exists, mtimeText(userBefore), userBefore.size, userAfter.exists, mtimeText(userAfter), userAfter.size, userCreated, userModified)
	t.Logf("(f) brigada-dir .claude.json (%s): before exists=%v mtime=%s size=%d; after exists=%v mtime=%s size=%d; created=%v modified=%v",
		brigJSON, brigBefore.exists, mtimeText(brigBefore), brigBefore.size, brigAfter.exists, mtimeText(brigAfter), brigAfter.size, brigCreated, brigModified)
	switch {
	case userChanged && !brigChanged:
		t.Logf("(f) answer: ~/.claude.json does NOT follow CLAUDE_CONFIG_DIR — the session modified only the stand-in HOME's .claude.json, beside .claude, not the brigada directory's")
	case brigChanged && !userChanged:
		t.Logf("(f) answer: .claude.json FOLLOWS CLAUDE_CONFIG_DIR — the session created or modified the .claude.json in the brigada directory, leaving the stand-in HOME's .claude.json unchanged")
	case !userChanged && !brigChanged:
		t.Logf("(f) answer: neither .claude.json was created or modified by this session (existence and mtime unchanged at both paths)")
	default:
		t.Logf("(f) answer: both .claude.json paths were created or modified (stand-in changed=%v, brigada-dir changed=%v)", userChanged, brigChanged)
	}
}

// personalConfigInBrigadaHome returns which planted personal entries
// (named relative to userClaude) are present in brigadaDir. An entry with
// a nil child list (settings.json, CLAUDE.md) is offending at any
// presence; a directory entry is offending when it is a symlink, is the
// user's own directory, or holds one of its planted children. State the
// CLI itself wrote into the brigada directory at a shared name such as
// plugins/ is not the user's and is not reported (amendment 12).
func personalConfigInBrigadaHome(brigadaDir, userClaude string, planted map[string][]string) []string {
	var names []string
	for name := range planted {
		names = append(names, name)
	}
	slices.Sort(names)
	var out []string
	for _, name := range names {
		children := planted[name]
		p := filepath.Join(brigadaDir, name)
		fi, err := os.Lstat(p)
		if err != nil {
			continue
		}
		if children == nil {
			out = append(out, name)
			continue
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			out = append(out, name+" (symlink)")
			continue
		}
		if resolved, err := os.Stat(p); err == nil {
			if own, err := os.Stat(filepath.Join(userClaude, name)); err == nil && os.SameFile(resolved, own) {
				out = append(out, name+" (the user's own)")
				continue
			}
		}
		for _, child := range children {
			if _, err := os.Lstat(filepath.Join(p, child)); err == nil {
				out = append(out, filepath.Join(name, child))
			}
		}
	}
	return out
}
