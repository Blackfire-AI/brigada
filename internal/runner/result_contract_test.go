package runner

import (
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
// contract's fields. This file holds all twenty-one of them in
// WorkerResult's field order; internal/engine/workerresult_contract_test.go
// holds the first thirteen entries of the same list, in the same order.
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
	{"progress", true, reflect.TypeOf([]string(nil))},
	{"extra_repos", true, reflect.TypeOf(map[string]string(nil))},
	{"head", true, reflect.TypeOf("")},
	{"merged_head", true, reflect.TypeOf("")},
	{"merge_conflicts", true, reflect.TypeOf([]string(nil))},
	{"changed_paths", true, reflect.TypeOf([]string(nil))},
	{"diffstat", true, reflect.TypeOf((*Diffstat)(nil))},
	{"unchanged", true, reflect.TypeOf(false)},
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

func TestWorkerResultStructFieldsPinned(t *testing.T) {
	got := workerResultStructFields(reflect.TypeOf(WorkerResult{}))
	if diffs := diffWorkerResultFieldSpecs(got, workerResultExpectedFields); len(diffs) != 0 {
		t.Errorf("WorkerResult fields differ from the pinned contract at %v:\n got %+v\nwant %+v", diffs, got, workerResultExpectedFields)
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

func TestWorkerResultRunnerOnlyFields(t *testing.T) {
	got := workerResultStructFields(reflect.TypeOf(WorkerResult{}))
	for _, want := range []workerResultFieldSpec{
		{"head", true, reflect.TypeOf("")},
		{"merged_head", true, reflect.TypeOf("")},
		{"changed_paths", true, reflect.TypeOf([]string(nil))},
		{"unchanged", true, reflect.TypeOf(false)},
	} {
		found := false
		for _, f := range got {
			if f.name == want.name {
				found = true
				if f != want {
					t.Errorf("WorkerResult field %q = %+v, want %+v", want.name, f, want)
				}
			}
		}
		if !found {
			t.Errorf("WorkerResult has no JSON field %q", want.name)
		}
	}
}

// workerResultPromptBlock returns the worker prompt's result block as a
// JSON object: the status alternation replaced by one status.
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
	spec := workerResultStructFields(reflect.TypeOf(WorkerResult{}))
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
				if f.typ != reflect.TypeOf(json.RawMessage(nil)) && f.typ.Kind() != reflect.String {
					t.Errorf("expected list %q type = %v, want string or json.RawMessage", key, f.typ)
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
					t.Errorf("WorkerResult waits_on type = %v, want json.RawMessage", f.typ)
				}
			} else if _, isString := val.(string); !isString || f.typ.Kind() != reflect.String {
				t.Errorf("prompt key %q value %T does not fit WorkerResult type %v", key, val, f.typ)
			}
		}
		if !found {
			t.Errorf("WorkerResult has no field for prompt key %q", key)
		}
	}

	for _, waitsOn := range []string{`12`, `"twelve"`, `{"id":12}`} {
		res := parseResult("```json\n{\"status\":\"needs_help\",\"question\":\"q\",\"waits_on\":" + waitsOn + "}\n```\n")
		if res.Status != statusNeedsHelp || string(res.WaitsOn) != waitsOn {
			t.Errorf("parseResult waits_on = %s (status %q), want %s verbatim", res.WaitsOn, res.Status, waitsOn)
		}
		b, err := json.Marshal(res)
		if err != nil || !strings.Contains(string(b), `"waits_on":`+waitsOn) {
			t.Errorf("marshaled result = %s (%v), want waits_on %s verbatim", b, err, waitsOn)
		}
	}
	broken := parseResult(`{"status":"needs_help","waits_on":[12,`)
	if broken.Status != statusFailed || broken.Reason != reasonNoResult {
		t.Errorf("syntactically malformed waits_on result = %+v, want failed/no-result", broken)
	}
}

func TestWorkerResultRoundTripAllFields(t *testing.T) {
	want := WorkerResult{
		Status:              statusDone,
		Summary:             "resolved the merge",
		Question:            "a non-zero question",
		Branch:              "task/1-1",
		Reason:              "runner recorded a non-zero reason",
		SalvageBranch:       "task/1-1-salvage",
		SalvageGuardRefused: true,
		SalvageFailed:       true,
		MergeAborted:        true,
		Discoveries:         "the merge ref moved during the round",
		CommitMessage:       "feat: resolve the merge\n\nResolved the conflict with main.",
		WaitsOn:             json.RawMessage("42"),
		Outside:             json.RawMessage(`[{"about":"brigada","text":"outside finding"}]`),
		Progress:            []string{"merged main", "resolved a.go"},
		ExtraRepos:          map[string]string{"extra-lib": "abc123def"},
		Head:                "head-round-1",
		MergedHead:          "merged-ref-head-1",
		MergeConflicts:      []string{"a.go"},
		ChangedPaths:        []string{"a.go", "b.go"},
		Diffstat:            &Diffstat{Files: 2, Added: 10, Removed: 3},
		Unchanged:           true,
	}
	b, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal WorkerResult: %v", err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err != nil {
		t.Fatalf("unmarshal marshaled block keys: %v", err)
	}
	if len(keys) != len(workerResultExpectedFields) {
		t.Errorf("marshaled block has %d keys, want %d: %s", len(keys), len(workerResultExpectedFields), b)
	}

	finalMessage := "Resolved the merge with main.\n\n```json\n" + string(b) + "\n```"
	got := parseResult(finalMessage)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseResult = %+v, want %+v", got, want)
	}
	v := reflect.ValueOf(got)
	for i := 0; i < v.NumField(); i++ {
		if v.Field(i).IsZero() {
			t.Errorf("parseResult field %s is at its zero value", v.Type().Field(i).Name)
		}
	}
}
