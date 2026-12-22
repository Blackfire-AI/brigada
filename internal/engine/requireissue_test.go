package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// issueRepo is a forge repository whose owner/repository is Acme/Widget.
const issueRepo = "https://forge.example.invalid/Acme/Widget.git"

// TestIssueNumbersNamed covers the collect (§6.1): refs, closes and the
// exact qualified lines of the project's own repository name numbers,
// once each, in order; every other line names nothing. The bare-number
// line is built from parts, so no source line holds one.
func TestIssueNumbersNamed(t *testing.T) {
	bare := "Refs " + "#" + "7"
	for _, row := range []struct {
		name   string
		refs   []int
		closes []int
		lines  []string
		repo   string
		want   []int
	}{
		{"refs and closes", []int{3, 4}, []int{4, 5}, nil, issueRepo, []int{3, 4, 5}},
		{"own Refs line", nil, nil, []string{"Refs Acme/Widget#7"}, issueRepo, []int{7}},
		{"own Closes line", nil, nil, []string{"Closes Acme/Widget#8"}, issueRepo, []int{8}},
		{"outer space trimmed", nil, nil, []string{"  Refs Acme/Widget#9\t"}, issueRepo, []int{9}},
		{"owner/repo any case", nil, nil, []string{"Refs acme/WIDGET#10"}, issueRepo, []int{10}},
		{"line and refs deduped", []int{7}, nil, []string{"Refs Acme/Widget#7", "Closes Acme/Widget#7"}, issueRepo, []int{7}},
		{"another repository", nil, nil, []string{"Refs Acme/Other#7", "Refs Other/Widget#7"}, issueRepo, nil},
		{"bare number", nil, nil, []string{bare}, issueRepo, nil},
		{"extra text", nil, nil, []string{"Refs Acme/Widget#7 and more", "see: Refs Acme/Widget#7", "Refs Acme/Widget#7."}, issueRepo, nil},
		{"two spaces", nil, nil, []string{"Refs  Acme/Widget#7"}, issueRepo, nil},
		{"word case", nil, nil, []string{"refs Acme/Widget#7", "CLOSES Acme/Widget#7", "Fixes Acme/Widget#7"}, issueRepo, nil},
		{"leading zero", nil, nil, []string{"Refs Acme/Widget#07", "Refs Acme/Widget#0"}, issueRepo, nil},
		{"sign", nil, nil, []string{"Refs Acme/Widget#+7", "Refs Acme/Widget#-7"}, issueRepo, nil},
		{"no number", nil, nil, []string{"Refs Acme/Widget#", "Refs Acme/Widget"}, issueRepo, nil},
		{"file repository", []int{2}, nil, []string{"Refs tmp/repo#7"}, "file:///tmp/repo", []int{2}},
	} {
		if got := issueNumbersNamed(row.refs, row.closes, row.lines, row.repo); !slices.Equal(got, row.want) {
			t.Errorf("%s: got %v, want %v", row.name, got, row.want)
		}
	}
	// The retro variant counts refs and Refs lines alone.
	if got := retroIssueNumbersNamed([]int{3}, []string{"Closes Acme/Widget#8", "Refs Acme/Widget#9"}, issueRepo); !slices.Equal(got, []int{3, 9}) {
		t.Errorf("retro: got %v, want [3 9]", got)
	}
	if got := retroIssueNumbersNamed(nil, []string{"Closes Acme/Widget#8"}, issueRepo); got != nil {
		t.Errorf("retro Closes line alone: got %v, want nothing", got)
	}
}

// fakeIssues is a counting fetch: each number's answer, the calls made.
type fakeIssues struct {
	calls   atomic.Int32
	answers map[int]func(ctx context.Context) (*Issue, error)
}

func (f *fakeIssues) fetch(ctx context.Context, n int) (*Issue, error) {
	f.calls.Add(1)
	if a, ok := f.answers[n]; ok {
		return a(ctx)
	}
	return &Issue{Number: n, State: "open"}, nil
}

func issueAnswer(iss *Issue, err error) func(context.Context) (*Issue, error) {
	return func(context.Context) (*Issue, error) { return iss, err }
}

// TestCheckIssueTasks covers the check (§6.1) over a counting fetch:
// open issues pass, each other answer refuses the task that named it,
// and the refusals before any read make none.
func TestCheckIssueTasks(t *testing.T) {
	ctx := context.Background()
	task := func(numbers ...int) []issueCheckTask {
		return []issueCheckTask{{Label: issueTaskLabel(2, "fix-flaky"), Named: numbers, Read: numbers}}
	}
	f := &fakeIssues{answers: map[int]func(context.Context) (*Issue, error){
		57: issueAnswer(nil, fmt.Errorf("%w (the forge answered 404)", ErrIssueNotFound)),
		12: issueAnswer(&Issue{Number: 12, State: "closed"}, nil),
		31: issueAnswer(&Issue{Number: 31, State: "open", PullRequest: true}, nil),
		40: issueAnswer(nil, fmt.Errorf("%w: gh is not logged in on the engine's host", ErrIssueRead)),
		41: issueAnswer(&Issue{Number: 41, State: "OPEN"}, nil),
	}}
	for _, row := range []struct {
		numbers []int
		want    string
	}{
		{[]int{57}, `task 2 "fix-flaky": issue 57 does not exist on the project's tracker`},
		{[]int{12}, `task 2 "fix-flaky": issue 12 is closed: name an open issue`},
		{[]int{31}, `task 2 "fix-flaky": 31 is a pull request, not an issue`},
		{[]int{40}, `task 2 "fix-flaky": the tracker could not be read, so require_issue refuses the task (nothing was created): gh is not logged in on the engine's host. Try again later. The user can turn require_issue off.`},
		{[]int{5, 41}, ""},
	} {
		err := checkIssueTasks(ctx, time.Minute, issueRepo, task(row.numbers...), f.fetch)
		if row.want == "" {
			if err != nil {
				t.Errorf("%v: err = %v, want none", row.numbers, err)
			}
			continue
		}
		if err == nil || err.Error() != row.want {
			t.Errorf("%v: err = %v\nwant %s", row.numbers, err, row.want)
		}
		if !errors.Is(err, ErrIssueRequired) || errors.Is(err, ErrIssueRead) || errors.Is(err, ErrIssueNotFound) {
			t.Errorf("%v: err %v is not ErrIssueRequired alone", row.numbers, err)
		}
	}

	// A number two tasks name is read once; the refusal names the first.
	f.calls.Store(0)
	two := []issueCheckTask{{Label: `task 1 "a"`, Named: []int{5, 12}, Read: []int{5, 12}}, {Label: `task 2 "b"`, Named: []int{12, 6}, Read: []int{12, 6}}}
	if err := checkIssueTasks(ctx, time.Minute, issueRepo, two, f.fetch); err == nil || !strings.HasPrefix(err.Error(), `task 1 "a": issue 12 is closed`) {
		t.Errorf("shared number: err = %v", err)
	}
	if n := f.calls.Load(); n != 2 {
		t.Errorf("shared number: %d reads, want 2 (stopping at the refusal)", n)
	}

	// 21 distinct numbers are refused before any read.
	f.calls.Store(0)
	var many []int
	for n := 101; n <= 121; n++ { // clear of the fake's refusing numbers
		many = append(many, n)
	}
	over := []issueCheckTask{{Label: `task 1 "a"`, Named: many[:15], Read: many[:15]}, {Label: `task 2 "b"`, Named: many[10:], Read: many[10:]}}
	err := checkIssueTasks(ctx, time.Minute, issueRepo, over, f.fetch)
	want := `task 2 "b": require_issue reads at most 20 distinct issues in one call, and this call names 21: split the plan into calls that name at most 20 each. Nothing was created.`
	if err == nil || err.Error() != want || !errors.Is(err, ErrIssueRequired) {
		t.Errorf("over the cap: err = %v\nwant %s", err, want)
	}
	if n := f.calls.Load(); n != 0 {
		t.Errorf("over the cap: %d reads, want none", n)
	}
	// 20 are read.
	if err := checkIssueTasks(ctx, time.Minute, issueRepo, task(many[:20]...), f.fetch); err != nil || f.calls.Load() != 20 {
		t.Errorf("at the cap: err = %v, %d reads", err, f.calls.Load())
	}

	// A task naming nothing is refused before any read, even beside one
	// that names a number.
	f.calls.Store(0)
	none := []issueCheckTask{{Label: `task 1 "a"`, Named: []int{5}, Read: []int{5}}, {Label: `task 2 "b"`}}
	if err := checkIssueTasks(ctx, time.Minute, issueRepo, none, f.fetch); err == nil || !strings.HasPrefix(err.Error(), `task 2 "b": require_issue is on for this project: an implement task`) {
		t.Errorf("none named: err = %v", err)
	}
	if n := f.calls.Load(); n != 0 {
		t.Errorf("none named: %d reads, want none", n)
	}
}

// TestCheckIssueTasksBound: a fetch that blocks until its ctx ends is cut
// by the check's one bound and fails closed. The test bound is short;
// the guard only catches a real hang.
func TestCheckIssueTasksBound(t *testing.T) {
	const bound = 50 * time.Millisecond
	f := &fakeIssues{answers: map[int]func(context.Context) (*Issue, error){
		9: func(ctx context.Context) (*Issue, error) {
			<-ctx.Done()
			return nil, fmt.Errorf("%w: gh failed: %v", ErrIssueRead, ctx.Err())
		},
	}}
	done := make(chan error, 1)
	go func() {
		done <- checkIssueTasks(context.Background(), bound, issueRepo,
			[]issueCheckTask{{Label: `task 3 "slow"`, Named: []int{4, 9, 10}, Read: []int{4, 9, 10}}}, f.fetch)
	}()
	select {
	case err := <-done:
		want := `task 3 "slow": the tracker could not be read, so require_issue refuses the task (nothing was created): the check took longer than 50ms. Try again later. The user can turn require_issue off.`
		if err == nil || err.Error() != want || !errors.Is(err, ErrIssueRequired) {
			t.Errorf("err = %v\nwant %s", err, want)
		}
		if n := f.calls.Load(); n != 2 {
			t.Errorf("%d reads, want 2 (the bound ends the check)", n)
		}
	case <-time.After(time.Minute):
		t.Fatal("the check did not end at its bound")
	}
}

// TestCheckIssuesTracker: the engine's check reads through the project's
// tracker with comments off, and a tracker that names no forge fails
// closed with no read.
func TestCheckIssuesTracker(t *testing.T) {
	var calls atomic.Int32
	var answer error
	e := newEnvCfg(t, func(c *Config) {
		c.IssueFetch = func(_ context.Context, repoURL string, n int, comments bool) (*Issue, error) {
			calls.Add(1)
			if comments {
				t.Error("the check asked for comments")
			}
			if answer != nil {
				return nil, answer
			}
			return &Issue{Number: n, State: "open"}, nil
		}
	})
	tasks := []issueCheckTask{{Label: `task 1 "a"`, Named: []int{7}, Read: []int{7}}}
	const github = "https://github.com/acme/widget.git"
	if err := e.eng.checkIssues(e.ctx, trackerSetting{}, github, tasks); err != nil || calls.Load() != 1 {
		t.Fatalf("open on GitHub: err = %v, %d reads", err, calls.Load())
	}
	answer = fmt.Errorf("%w: gh is missing on the engine's host, so the forge cannot be read", ErrIssueRead)
	err := e.eng.checkIssues(e.ctx, trackerSetting{Kind: TrackerGitHub}, github, tasks)
	if err == nil || !strings.Contains(err.Error(), "the tracker could not be read, so require_issue refuses the task (nothing was created): gh is missing") || errors.Is(err, ErrIssueRead) {
		t.Errorf("ErrIssueRead: err = %v", err)
	}
	calls.Store(0)
	for name, row := range map[string]struct {
		tracker trackerSetting
		repo    string
		reason  string
	}{
		"tracker none":      {trackerSetting{Kind: TrackerNone}, github, "the project's tracker setting is none"},
		"unset off GitHub":  {trackerSetting{}, issueRepo, "the repository is not on GitHub and the project sets no tracker"},
		"none off GitHub":   {trackerSetting{Kind: TrackerNone}, issueRepo, "the project's tracker setting is none"},
		"unset file remote": {trackerSetting{}, "file:///tmp/repo", "the repository is not on GitHub"},
	} {
		err := e.eng.checkIssues(e.ctx, row.tracker, row.repo, tasks)
		if err == nil || !strings.HasPrefix(err.Error(), `task 1 "a": the tracker could not be read, so require_issue refuses the task (nothing was created): `+row.reason) || !errors.Is(err, ErrIssueRequired) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("a tracker naming no forge was read %d times", n)
	}
}

// TestIssueNoneNamedRefusal pins the none-named texts (§6.1): the
// implement and retro wordings, each with the project's own
// owner/repository and in the variant for a repository that names none.
func TestIssueNoneNamedRefusal(t *testing.T) {
	label := issueTaskLabel(2, "fix-flaky")
	for _, row := range []struct {
		repo  string
		retro bool
		want  string
	}{
		{issueRepo, false, `task 2 "fix-flaky": require_issue is on for this project: an implement task names its change's issue, in refs (or closes), or in commit_lines as the exact line "Refs Acme/Widget#n" for this project's repository Acme/Widget. If the change has no issue, ask the requester, or the user with ask_user, to have one opened. Then call again.`},
		{"file:///tmp/repo", false, `task 2 "fix-flaky": require_issue is on for this project: an implement task names its change's issue in refs (or closes); this project's repository names no owner/repository, so no commit_lines entry can name one. If the change has no issue, ask the requester, or the user with ask_user, to have one opened. Then call again.`},
		{issueRepo, true, `task 2 "fix-flaky": require_issue is on for this project: a retro names its change's issue in refs, or in commit_lines as the exact line "Refs Acme/Widget#n" for this project's repository Acme/Widget; a retro takes no closes, and a "Closes ..." line does not count. If the change has no issue, ask the user with ask_user to have one opened. Then call again.`},
		{"file:///tmp/repo", true, `task 2 "fix-flaky": require_issue is on for this project: a retro names its change's issue in refs; this project's repository names no owner/repository, so no commit_lines entry can name one, and a retro takes no closes. If the change has no issue, ask the user with ask_user to have one opened. Then call again.`},
	} {
		err := issueNoneNamedRefusal(label, row.repo, row.retro)
		if err == nil || err.Error() != row.want || !errors.Is(err, ErrIssueRequired) {
			t.Errorf("%s retro=%v:\n got %v\nwant %s", row.repo, row.retro, err, row.want)
		}
	}
	// The check selects the retro wording by the task's flag.
	err := checkIssueTasks(context.Background(), time.Minute, issueRepo, []issueCheckTask{{Label: label, Retro: true}}, nil)
	if err == nil || !strings.Contains(err.Error(), "a retro names its change's issue in refs") {
		t.Errorf("retro task: err = %v", err)
	}
}

// TestRequireIssueWarning covers the set-time warning (§6.1) in both
// directions: turning the setting on with no tracker to read, and
// leaving the project without one while it is on. It is applied, never
// refused, and a set naming neither key earns nothing.
func TestRequireIssueWarning(t *testing.T) {
	e := newEnv(t)
	set := func(values map[string]string) string {
		t.Helper()
		got, err := e.eng.SetProjectSettings(e.ctx, envRepo, values)
		if err != nil {
			t.Fatalf("set %v: %v", values, err)
		}
		return got.Warning
	}
	if w := set(map[string]string{SettingRequireIssue: "true"}); w != requireIssueNoTrackerWarning {
		t.Errorf("on, unset off GitHub: warning %q", w)
	}
	if s := settingOf(t, *mustSettings(t, e), SettingRequireIssue); s.Value != "true" || s.Source != SourceLocal {
		t.Errorf("require_issue = %+v, want true set", s)
	}
	if w := set(map[string]string{SettingTracker: TrackerGitea, SettingTrackerURL: "https://forge.example.invalid"}); w != "" {
		t.Errorf("gitea named: warning %q", w)
	}
	if w := set(map[string]string{SettingTracker: TrackerNone}); w != requireIssueNoTrackerWarning {
		t.Errorf("tracker none while on: warning %q", w)
	}
	if w := set(map[string]string{SettingGatePlan: GateAsk}); w != "" {
		t.Errorf("an unrelated key: warning %q", w)
	}
	// On GitHub an unset tracker reads gh: no warning, until none.
	e.exec("UPDATE projects SET repo_url = ? WHERE id = ?", "github.com/acme/widget", e.project)
	if w := set(map[string]string{SettingTracker: ""}); w != "" {
		t.Errorf("unset on GitHub: warning %q", w)
	}
	if w := set(map[string]string{SettingRequireIssue: "false", SettingTracker: TrackerNone}); w != "" {
		t.Errorf("off: warning %q", w)
	}
	if w := set(map[string]string{SettingRequireIssue: "true"}); w != requireIssueNoTrackerWarning {
		t.Errorf("on, tracker none: warning %q", w)
	}
}

// TestImportRequireIssue: the file key round-trips through the import,
// shown as imported, with the warning when no tracker can be read.
func TestImportRequireIssue(t *testing.T) {
	e := newEnv(t)
	res := e.importCfg(cfgFile("require_issue: true\n"), false)
	if s := settingOf(t, *res.Settings, SettingRequireIssue); s.Value != "true" || s.Source != SourceImported {
		t.Errorf("require_issue = %+v, want true imported", s)
	}
	if res.Settings.Warning != requireIssueNoTrackerWarning {
		t.Errorf("warning %q", res.Settings.Warning)
	}
	res = e.importCfg(cfgFile("require_issue: true\ntracker: gitea\ntracker_url: https://forge.example.invalid\n"), false)
	if res.Settings.Warning != "" {
		t.Errorf("with a tracker: warning %q", res.Settings.Warning)
	}
	res = e.importCfg(cfgFile("tracker: gitea\ntracker_url: https://forge.example.invalid\n"), false)
	if s := settingOf(t, *res.Settings, SettingRequireIssue); s.Value != "false" || !s.Default {
		t.Errorf("dropped: require_issue = %+v, want the false default", s)
	}
	if _, err := ParseProjectConfig(cfgFile("require_issue: maybe\n")); !errors.Is(err, ErrInvalidSetting) {
		t.Errorf("maybe: err = %v", err)
	}
}
