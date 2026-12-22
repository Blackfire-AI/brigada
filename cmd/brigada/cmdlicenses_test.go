package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada"
)

// licensesTexts are the three licence files in print order, as the
// binary embeds them.
var licensesTexts = []struct{ name, text string }{
	{"LICENSE", brigada.License},
	{"NOTICE", brigada.Notice},
	{"THIRD_PARTY_NOTICES.md", brigada.ThirdPartyNotices},
}

// licensesOutput is the exact stdout of brigada licenses: each file's
// bytes verbatim under its header line, in order. Each embedded text
// must also be the root file on disk, so the binary ships the
// repository's current licences.
func licensesOutput(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, f := range licensesTexts {
		disk, err := os.ReadFile(docPath(f.name))
		if err != nil {
			t.Fatal(err)
		}
		if string(disk) != f.text {
			t.Fatalf("%s: the embedded text is not the root file on disk", f.name)
		}
		b.WriteString("=== " + f.name + " ===\n")
		b.WriteString(f.text)
	}
	return b.String()
}

func unsetHome(t *testing.T) {
	t.Helper()
	if v, ok := os.LookupEnv("HOME"); ok {
		t.Cleanup(func() { os.Setenv("HOME", v) })
	}
	os.Unsetenv("HOME")
}

// firstDiff is the first byte where two texts differ, or the shorter
// length: a failure names the spot without dumping the whole output.
func firstDiff(a, b string) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

func TestLicensesPrintsTheLicenceFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	unsetHome(t)
	want := licensesOutput(t)
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"licenses"}, &out, &errb); code != 0 {
		t.Fatalf("licenses: exit %d, want 0; stderr %q", code, errb.String())
	}
	if errb.Len() != 0 {
		t.Errorf("licenses wrote to stderr: %q", errb.String())
	}
	if got := out.String(); got != want {
		t.Errorf("licenses stdout is not the three files verbatim under their headers in order: %d bytes, want %d, first difference at byte %d", len(got), len(want), firstDiff(got, want))
	}
}

func TestLicensesCommonFlagsIgnored(t *testing.T) {
	t.Chdir(t.TempDir())
	unsetHome(t)
	want := licensesOutput(t)
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	var out, errb bytes.Buffer
	args := []string{"licenses", "--state-dir", missing, "--config", missing}
	if code := run(context.Background(), args, &out, &errb); code != 0 {
		t.Fatalf("licenses with nonexistent --state-dir and --config: exit %d, want 0; stderr %q", code, errb.String())
	}
	if got := out.String(); got != want {
		t.Errorf("licenses output changed with the common flags set: first difference at byte %d", firstDiff(got, want))
	}
}

func TestLicensesHelp(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"licenses", "--help"}, &out, &errb); code != 0 {
		t.Fatalf("licenses --help: exit %d, want 0; stderr %q", code, errb.String())
	}
	got := out.String()
	if !strings.HasPrefix(got, "Usage: brigada licenses\n") {
		t.Errorf("licenses --help usage line: %q", got)
	}
	for _, f := range licensesTexts {
		if !strings.Contains(got, f.name) {
			t.Errorf("licenses --help does not name %s", f.name)
		}
	}
}

func TestLicensesInTopHelp(t *testing.T) {
	var b bytes.Buffer
	if !strings.Contains(topHelp(&b), "\tlicenses ") {
		t.Error("topHelp does not list licenses")
	}
}

func TestLicensesPositionalUsageError(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"licenses", "extra"}, &out, &errb); code != 2 {
		t.Fatalf("licenses extra: exit %d, want 2", code)
	}
	if out.Len() != 0 {
		t.Errorf("licenses extra wrote to stdout: %q", out.String())
	}
	want := "brigada: licenses takes no positional arguments\nRun 'brigada licenses --help' for usage.\n"
	if errb.String() != want {
		t.Errorf("licenses extra stderr = %q, want %q", errb.String(), want)
	}
}
