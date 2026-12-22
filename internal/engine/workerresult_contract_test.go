package engine

import (
	"database/sql"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/prompt"
)

type workerResultFieldSpec struct {
	name      string
	omitempty bool
	typ       reflect.Type
}

// workerResultExpectedFields is the one ordered list of the worker result
// contract's fields. This file holds the first thirteen entries of that
// list, in the same order; internal/runner/result_contract_test.go holds
// all twenty-one entries of the one list, in WorkerResult's field order.
var workerResultExpectedFields = []workerResultFieldSpec{
	{"status", false, reflect.TypeOf("")},
	{"summary", true, reflect.TypeOf("")},
	{"question", true, reflect.TypeOf("")},
	{"branch", true, reflect.TypeOf("")},
	{"reason", true, reflect.TypeOf("")},
	{"salvage_branch", true, reflect.TypeOf("")},
	{"salvage_guard_refused", true, reflect.TypeOf(false)},
	{"salvage_failed", true, reflect.TypeOf(false)},
	{"merge_aborted", true, reflect.TypeOf(false)},
	{"discoveries", true, reflect.TypeOf("")},
	{"commit_message", true, reflect.TypeOf("")},
	{"waits_on", true, reflect.TypeOf(json.RawMessage(nil))},
	{"outside", true, reflect.TypeOf(json.RawMessage(nil))},
}

func workerResultStructFields(t reflect.Type) []workerResultFieldSpec {
	var out []workerResultFieldSpec
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		parts := strings.Split(f.Tag.Get("json"), ",")
		name := parts[0]
		if name == "" {
			name = f.Name
		}
		omit := slices.Contains(parts[1:], "omitempty")
		out = append(out, workerResultFieldSpec{name: name, omitempty: omit, typ: f.Type})
	}
	return out
}

func diffWorkerResultFieldSpecs(got, want []workerResultFieldSpec) []string {
	var diffs []string
	for i, w := range want {
		if i >= len(got) || got[i] != w {
			diffs = append(diffs, w.name)
		}
	}
	for i := len(want); i < len(got); i++ {
		diffs = append(diffs, got[i].name)
	}
	return diffs
}

func TestWorkerResultFieldsPinned(t *testing.T) {
	got := workerResultStructFields(reflect.TypeOf(workerResultFields{}))
	if diffs := diffWorkerResultFieldSpecs(got, workerResultExpectedFields); len(diffs) != 0 {
		t.Errorf("workerResultFields fields differ from the pinned contract at %v:\n got %+v\nwant %+v", diffs, got, workerResultExpectedFields)
	}
}

func TestWorkerResultFieldComparisonDetectsDrift(t *testing.T) {
	want := []workerResultFieldSpec{
		{"status", false, reflect.TypeOf("")},
		{"waits_on", true, reflect.TypeOf(json.RawMessage(nil))},
	}
	t.Run("renamed tag", func(t *testing.T) {
		type renamed struct {
			Status  string          `json:"status"`
			WaitsOn json.RawMessage `json:"wait_on,omitempty"`
		}
		diffs := diffWorkerResultFieldSpecs(workerResultStructFields(reflect.TypeOf(renamed{})), want)
		if !slices.Equal(diffs, []string{"waits_on"}) {
			t.Errorf("diffs = %v, want [waits_on]", diffs)
		}
	})
	t.Run("changed type", func(t *testing.T) {
		type changedType struct {
			Status  string `json:"status"`
			WaitsOn string `json:"waits_on,omitempty"`
		}
		diffs := diffWorkerResultFieldSpecs(workerResultStructFields(reflect.TypeOf(changedType{})), want)
		if !slices.Equal(diffs, []string{"waits_on"}) {
			t.Errorf("diffs = %v, want [waits_on]", diffs)
		}
	})
}

func TestWorkerResultRunnerOnlyKeysDecoded(t *testing.T) {
	const result = `{"status":"done","summary":"resolved the merge","branch":"task/1-1","head":"head-round-1","merged_head":"merged-ref-head-1","changed_paths":["a.go","b.go"],"unchanged":true}`
	if wr, ok := parseWorkerResult(result); !ok || wr.Status != workerDone || wr.Summary != "resolved the merge" {
		t.Errorf("parseWorkerResult = %+v, %v, want the done block", wr, ok)
	}
	var hf headField
	if err := json.Unmarshal([]byte(result), &hf); err != nil {
		t.Fatal(err)
	}
	var mh struct {
		MergedHead string `json:"merged_head"`
	}
	if err := json.Unmarshal([]byte(result), &mh); err != nil {
		t.Fatal(err)
	}
	var cp struct {
		ChangedPaths []string `json:"changed_paths"`
		Unchanged    bool     `json:"unchanged"`
	}
	if err := json.Unmarshal([]byte(result), &cp); err != nil {
		t.Fatal(err)
	}
	if hf.Head != "head-round-1" {
		t.Errorf("headField.Head = %q (%T), want head-round-1", hf.Head, hf.Head)
	}
	if mh.MergedHead != "merged-ref-head-1" {
		t.Errorf("merged_head = %q (%T), want merged-ref-head-1", mh.MergedHead, mh.MergedHead)
	}
	if !slices.Equal(cp.ChangedPaths, []string{"a.go", "b.go"}) {
		t.Errorf("changed_paths = %#v, want [a.go b.go]", cp.ChangedPaths)
	}
	if !cp.Unchanged {
		t.Errorf("unchanged = %v (%T), want true", cp.Unchanged, cp.Unchanged)
	}
}

func workerResultPromptBlock(t *testing.T) map[string]any {
	t.Helper()
	p := prompt.ComposeWorkerPrompt("the spec", "", "")
	_, rest, ok := strings.Cut(p, "End your final message with exactly one JSON result block")
	if !ok {
		t.Fatal("worker prompt has no result block instruction")
	}
	_, rest, ok = strings.Cut(rest, "\n\n")
	if !ok {
		t.Fatal("worker prompt result block has no opening blank line")
	}
	block, _, ok := strings.Cut(rest, "\n\n")
	if !ok {
		t.Fatal("worker prompt result block has no closing blank line")
	}
	block = strings.Replace(block, `"done" | "needs_help" | "failed"`, `"done"`, 1)
	dec := json.NewDecoder(strings.NewReader(block))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode the prompt's result block %q: %v", block, err)
	}
	return m
}

func TestWorkerResultPromptKeysContract(t *testing.T) {
	block := workerResultPromptBlock(t)
	spec := workerResultStructFields(reflect.TypeOf(workerResultFields{}))
	for _, key := range []string{"status", "summary", "question", "waits_on", "branch", "discoveries", "commit_message"} {
		if _, ok := block[key]; !ok {
			t.Errorf("the prompt's result block does not name %q", key)
		}
	}
	for key, val := range block {
		inList := false
		for _, f := range workerResultExpectedFields {
			if f.name == key {
				inList = true
				if key == "waits_on" && f.typ != reflect.TypeOf(json.RawMessage(nil)) {
					t.Errorf("expected list waits_on type = %v, want json.RawMessage", f.typ)
				}
				if key != "waits_on" && f.typ.Kind() != reflect.String {
					t.Errorf("expected list %q type = %v, want string", key, f.typ)
				}
			}
		}
		if !inList {
			t.Errorf("expected list has no prompt key %q", key)
		}
		found := false
		for _, f := range spec {
			if f.name != key {
				continue
			}
			found = true
			if key == "waits_on" {
				if f.typ != reflect.TypeOf(json.RawMessage(nil)) {
					t.Errorf("workerResultFields waits_on type = %v, want json.RawMessage", f.typ)
				}
			} else if _, isString := val.(string); !isString || f.typ.Kind() != reflect.String {
				t.Errorf("prompt key %q value %T does not fit workerResultFields type %v", key, val, f.typ)
			}
		}
		if !found {
			t.Errorf("workerResultFields has no field for prompt key %q", key)
		}
	}

	for _, waitsOn := range []string{`12`, `"twelve"`, `{"id":12}`} {
		in := `{"status":"needs_help","summary":"blocked","waits_on":` + waitsOn + `}`
		wr, ok := parseWorkerResult(in)
		if !ok || string(wr.WaitsOn) != waitsOn {
			t.Errorf("parseWorkerResult waits_on = %s (ok %v), want %s verbatim", wr.WaitsOn, ok, waitsOn)
		}
		msg := workerResultMessage(in)
		if !strings.Contains(msg, `"waits_on":`+waitsOn) {
			t.Errorf("workerResultMessage = %s, want waits_on %s verbatim", msg, waitsOn)
		}
	}
	const broken = `{"status":"done","summary":"s","waits_on":[12,`
	if _, ok := parseWorkerResult(broken); ok {
		t.Errorf("parseWorkerResult accepted malformed JSON %s", broken)
	}
	var fallback map[string]any
	if err := json.Unmarshal([]byte(workerResultMessage(broken)), &fallback); err != nil {
		t.Fatalf("workerResultMessage fallback is not JSON: %v", err)
	}
	if fallback["status"] != "unknown" {
		t.Errorf("workerResultMessage fallback status = %v, want unknown", fallback["status"])
	}
}

// workerResultAllKeysBlock mirrors type WorkerResult struct (in
// internal/runner/result.go) field for field, all twenty-one keys in its
// field order, none at its zero value. It is a JSON literal because
// internal/runner imports internal/engine, so package engine can neither
// import internal/runner nor marshal a runner.WorkerResult, and this
// package has no external test package to bridge them.
const workerResultAllKeysBlock = `{
	"status": "done",
	"summary": "resolved the merge",
	"question": "a non-zero question",
	"branch": "task/1-1",
	"reason": "runner recorded a non-zero reason",
	"salvage_branch": "task/1-1-salvage",
	"salvage_guard_refused": true,
	"salvage_failed": true,
	"merge_aborted": true,
	"discoveries": "the merge ref moved during the round",
	"commit_message": "feat: resolve the merge\n\nResolved the conflict with main.",
	"waits_on": 42,
	"outside": [{"about":"brigada","text":"outside finding"}],
	"progress": ["merged main", "resolved a.go"],
	"extra_repos": {"extra-lib": "abc123def"},
	"head": "head-round-1",
	"merged_head": "merged-ref-head-1",
	"merge_conflicts": ["a.go"],
	"changed_paths": ["a.go", "b.go"],
	"diffstat": {"files": 2, "added": 10, "removed": 3},
	"unchanged": true
}`

func TestWorkerResultCompletionContract(t *testing.T) {
	decodeMap := func(s string) map[string]any {
		t.Helper()
		dec := json.NewDecoder(strings.NewReader(s))
		dec.UseNumber()
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("decode result JSON: %v", err)
		}
		return m
	}
	wantAll := decodeMap(workerResultAllKeysBlock)
	runnerOnlyKeys := []string{"progress", "extra_repos", "head", "merged_head", "merge_conflicts", "changed_paths", "diffstat", "unchanged"}
	if len(wantAll) != 21 {
		t.Fatalf("literal block has %d keys, want 21", len(wantAll))
	}
	for _, f := range workerResultExpectedFields {
		if _, ok := wantAll[f.name]; !ok {
			t.Fatalf("literal block is missing key %q", f.name)
		}
	}
	for _, k := range runnerOnlyKeys {
		if _, ok := wantAll[k]; !ok {
			t.Fatalf("literal block is missing runner-only key %q", k)
		}
	}

	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)

	e.landConflict(author)
	g := e.authorLease(author)
	if g == nil || g.Kind != KindFix || g.ConflictRef != "main" {
		t.Fatalf("the conflict round's grant = %+v, want a fix job naming main", g)
	}
	c := Completion{Result: workerResultAllKeysBlock, CheckResult: passCheck, SessionID: authorSession}
	if ans := e.complete(g, c); ans != AnsOK {
		t.Fatalf("complete the conflict round: %s", ans)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskReviewing {
		t.Fatalf("task state after the conflict round = %q, want %q (done path)", state, taskReviewing)
	}
	if status := e.str("SELECT status FROM jobs WHERE id = ?", g.JobID); status != statusDone {
		t.Fatalf("job status = %q, want done", status)
	}

	page, err := e.eng.History(e.ctx, HistoryQuery{JobID: g.JobID})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	var completedEventID, msgEventID int64
	var content, authorName string
	foundMsg := false
	for _, it := range page.Items {
		if it.Type == "event" && it.Kind == evJobCompleted {
			completedEventID = it.ID
		}
		if it.Type == "message" && it.Kind == msgKindWorkerResult {
			foundMsg = true
			content = it.Content
			authorName = it.Author
			msgEventID = it.EventID
		}
	}
	if !foundMsg || completedEventID == 0 || authorName != authorWorker || msgEventID != completedEventID {
		t.Fatalf("worker_result message: found=%v author=%q msgEvent=%d completedEvent=%d", foundMsg, authorName, msgEventID, completedEventID)
	}
	gotMsg := decodeMap(content)
	for _, f := range workerResultExpectedFields {
		gv, ok := gotMsg[f.name]
		if !ok {
			t.Errorf("worker_result message drops key %q", f.name)
			continue
		}
		if wv := wantAll[f.name]; !reflect.DeepEqual(gv, wv) {
			t.Errorf("worker_result message[%q] = %v, want %v", f.name, gv, wv)
		}
	}
	for _, k := range runnerOnlyKeys {
		if _, ok := gotMsg[k]; ok {
			t.Errorf("worker_result message carries runner-only key %q, want it absent", k)
		}
	}
	if len(gotMsg) != len(workerResultExpectedFields) {
		t.Errorf("worker_result message has %d keys, want %d: %s", len(gotMsg), len(workerResultExpectedFields), content)
	}

	var blockVals struct {
		Head         string   `json:"head"`
		MergedHead   string   `json:"merged_head"`
		ChangedPaths []string `json:"changed_paths"`
	}
	if err := json.Unmarshal([]byte(workerResultAllKeysBlock), &blockVals); err != nil {
		t.Fatal(err)
	}
	if got := e.str("SELECT COALESCE(merged_head, '') FROM jobs WHERE id = ?", g.JobID); got != blockVals.MergedHead {
		t.Errorf("jobs.merged_head = %q, want %q", got, blockVals.MergedHead)
	}
	wantPathsJSON, err := json.Marshal(blockVals.ChangedPaths)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.str("SELECT COALESCE(changed_paths, '') FROM tasks WHERE id = ?", e.task); got != string(wantPathsJSON) {
		t.Errorf("tasks.changed_paths = %s, want %s", got, wantPathsJSON)
	}
	stored := e.str("SELECT COALESCE(result, '') FROM jobs WHERE id = ?", g.JobID)
	if got := jobResultText(stored); got != workerResultAllKeysBlock {
		t.Errorf("jobs.result block = %s, want the completion block verbatim", got)
	}
	var approvedHead string
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		var err error
		approvedHead, err = approvedHeadTx(tx, e.task)
		return err
	}); err != nil {
		t.Fatalf("approvedHeadTx: %v", err)
	}
	if approvedHead != blockVals.Head {
		t.Errorf("approvedHeadTx = %q, want the block's head %q", approvedHead, blockVals.Head)
	}

	if got := completionStatus(c); got != wantAll["status"] {
		t.Errorf("completionStatus = %q, want the block's status %v", got, wantAll["status"])
	}
}
