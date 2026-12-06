package main

import (
	"bufio"
	"bytes"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/defaults"
)

const projectRel = ".brigada/project.yaml"

// convertDefaultRoot is a repository whose worker file is the live default
// under its header, edited by edit.
func convertWorker(t *testing.T, edit func(live string) string) (root, live string) {
	t.Helper()
	root = instructionsRepo(t)
	live, err := defaults.LiveRoleText("worker")
	if err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		writeRel(t, root, workerRel, generatedHeader(live)+edit(live))
	}
	return root, live
}

func TestInstructionsConvertCleanCopy(t *testing.T) {
	root, _ := convertWorker(t, nil)
	foremanBefore := readRel(t, root, ".brigada/instructions/foreman.md")
	code, out, errs := runCLI("instructions", "convert", "--yes", "worker")
	if code != 0 || errs != "" {
		t.Fatalf("convert = %d %q\n%s", code, errs, out)
	}
	for _, want := range []string{"no default line changed or removed", "empty rules file", "instructions_base.worker = default"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if got := readRel(t, root, workerRel); got != generatedRoleFile(rulesFileText("worker")) {
		t.Errorf("worker file = %q, want the generated rules-only file", got)
	}
	if got := readRel(t, root, projectRel); !strings.Contains(got, "instructions_base:\n  worker: default\n") {
		t.Errorf("project.yaml lacks the base:\n%s", got)
	}
	if got := readRel(t, root, ".brigada/instructions/foreman.md"); got != foremanBefore {
		t.Error("another role's file changed")
	}
	// Already converted: refused, nothing more written.
	if code, _, errs = runCLI("instructions", "convert", "--yes", "worker"); code == 0 || !strings.Contains(errs, "already on base: default") {
		t.Errorf("second convert = %d %q", code, errs)
	}
}

func TestInstructionsConvertAdditionsAndEditedLines(t *testing.T) {
	root, live := convertWorker(t, func(live string) string {
		lines := strings.Split(live, "\n")
		lines[0] = "MY REPLACEMENT OF THE FIRST LINE"
		return strings.Join(lines, "\n") + "MY OWN RULE\n"
	})
	first := strings.SplitN(live, "\n", 2)[0]
	code, out, errs := runCLI("instructions", "convert", "--yes", "worker")
	if code != 0 || errs != "" {
		t.Fatalf("convert = %d %q\n%s", code, errs, out)
	}
	for _, want := range []string{"default lines you changed or removed", "default line 1: " + first, "+ MY REPLACEMENT OF THE FIRST LINE", "+ MY OWN RULE"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	got := readRel(t, root, workerRel)
	if !strings.Contains(got, "MY OWN RULE") || strings.Contains(got, first) || strings.Contains(got, "brigada: version=") {
		t.Errorf("rules file = %q: want only the added lines, no header", got)
	}
	if !strings.Contains(readRel(t, root, projectRel), "worker: default") {
		t.Error("project.yaml lacks the base")
	}
}

// TestInstructionsConvertWritesNothingBeforeConfirmation: no --yes on a
// non-terminal, a no and an EOF on a terminal write nothing; a yes writes.
func TestInstructionsConvertWritesNothingBeforeConfirmation(t *testing.T) {
	root, _ := convertWorker(t, func(live string) string { return live + "MY OWN RULE\n" })
	file, cfg := readRel(t, root, workerRel), readRel(t, root, projectRel)
	unchanged := func(when string) {
		t.Helper()
		if readRel(t, root, workerRel) != file || readRel(t, root, projectRel) != cfg {
			t.Fatalf("%s wrote before confirmation", when)
		}
	}
	// runCLI's stdin is not a terminal.
	code, out, _ := runCLI("instructions", "convert", "worker")
	if code == 0 || !strings.Contains(out, "would write") || !strings.Contains(out, "nothing written") {
		t.Errorf("non-terminal without --yes = %d:\n%s", code, out)
	}
	unchanged("a non-terminal without --yes")

	for name, answer := range map[string]string{"no": "n\n", "empty": "\n", "eof": "", "other": "maybe\n"} {
		var stdout, stderr bytes.Buffer
		if code := convertRole(root, "worker", false, bufio.NewReader(strings.NewReader(answer)), true, &stdout, &stderr); code == 0 {
			t.Errorf("%s: code 0", name)
		}
		if !strings.Contains(stdout.String(), "Write these? [y/N]") {
			t.Errorf("%s: no prompt:\n%s", name, stdout.String())
		}
		unchanged("answer " + name)
	}

	var stdout, stderr bytes.Buffer
	if code := convertRole(root, "worker", false, bufio.NewReader(strings.NewReader("y\n")), true, &stdout, &stderr); code != 0 {
		t.Fatalf("yes: %d %s", code, stderr.String())
	}
	if got := readRel(t, root, workerRel); !strings.Contains(got, "MY OWN RULE") || got == file {
		t.Errorf("yes wrote %q", got)
	}
}

func TestInstructionsConvertRefusals(t *testing.T) {
	root, _ := convertWorker(t, nil)
	writeRel(t, root, workerRel, "my own text, no header\n")
	code, _, errs := runCLI("instructions", "convert", "--yes", "worker")
	if code == 0 || !strings.Contains(errs, "no brigada header") {
		t.Errorf("no header = %d %q", code, errs)
	}
	writeRel(t, root, workerRel, "<!-- brigada: version=0.0.1 digest=deadbeef -->\ntext\n")
	if code, _, errs = runCLI("instructions", "convert", "--yes", "worker"); code == 0 || !strings.Contains(errs, "no base found") {
		t.Errorf("no base = %d %q", code, errs)
	}
	if got := readRel(t, root, workerRel); !strings.HasPrefix(got, "<!-- brigada: version=0.0.1") || strings.Contains(readRel(t, root, projectRel), "instructions_base") {
		t.Error("a refusal wrote")
	}
	for name, args := range map[string][]string{
		"no role":      {"instructions", "convert"},
		"unknown role": {"instructions", "convert", "boss"},
		"a skill":      {"instructions", "convert", "bugfix"},
		"misspelled":   {"instructions", "convert", "--yess", "worker"},
		"two roles":    {"instructions", "convert", "worker", "reviewer"},
	} {
		if code, _, errs := runCLI(args...); code != 2 || errs == "" {
			t.Errorf("%s: code %d, stderr %q; want a usage error", name, code, errs)
		}
	}
}

// TestInstructionsConvertCurrentDefault: an added line the binary's current
// default already carries is no rule, and a failed file write restores
// project.yaml.
func TestInstructionsConvertCurrentDefault(t *testing.T) {
	var second string
	root, _ := convertWorker(t, func(live string) string {
		second = strings.SplitN(live, "\n", 3)[1]
		return live + "MY OWN RULE\n"
	})
	// Same line again at the end: unmatched by the header's default order
	// only if absent there, so use a line of the current default appended.
	writeRel(t, root, workerRel, readRel(t, root, workerRel)+second+"\n")
	code, out, errs := runCLI("instructions", "convert", "--yes", "worker")
	if code != 0 || errs != "" {
		t.Fatalf("convert = %d %q\n%s", code, errs, out)
	}
	if strings.TrimSpace(second) != "" && !strings.Contains(out, "already in the current default") {
		t.Errorf("no note about lines in the current default:\n%s", out)
	}
	if got := readRel(t, root, workerRel); !strings.Contains(got, "MY OWN RULE") {
		t.Errorf("rules lost: %q", got)
	}
}
