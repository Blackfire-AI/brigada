package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testLicense = "\n   A licence\n\n\ttext.\n"
	testNotice  = "brigada\nCopyright 2026 Blackfire AI\n\n# Copyright of a comment.\n"
)

func gen(t *testing.T, license, notice string) (string, error) {
	t.Helper()
	out, err := generate("LICENSE", []byte(license), "NOTICE", []byte(notice))
	return string(out), err
}

func TestHolderComesFromNotice(t *testing.T) {
	for _, c := range []struct{ notice, holder string }{
		{testNotice, "2026 Blackfire AI"},
		{"x\nCopyright 1999, 2001 Someone <a@b.example>\n", "1999, 2001 Someone <a@b.example>"},
	} {
		out, err := gen(t, testLicense, c.notice)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "\nCopyright: "+c.holder+"\nLicense: Apache-2.0\n") {
			t.Errorf("holder %q is not the Copyright field:\n%s", c.holder, out)
		}
	}
}

func TestHolderNeedsExactlyOneLine(t *testing.T) {
	for _, notice := range []string{
		"brigada\n",
		"# Copyright 2026 A\n Copyright 2026 B\ncopyright 2026 C\n",
		"Copyright 2026 A\nCopyright 2026 B\n",
		"Copyright \n",
	} {
		if _, err := gen(t, testLicense, notice); err == nil || !strings.HasPrefix(err.Error(), "NOTICE: ") {
			t.Errorf("notice %q: error %v, want one naming NOTICE", notice, err)
		}
	}
}

func TestRefusesWhatCannotRoundTrip(t *testing.T) {
	for _, bad := range []string{"a\r\n", "a\xff\n", "a\n.\n", "a\n \t\n", "a", ""} {
		good := "Copyright 2026 A\n"
		if _, err := gen(t, bad, good); err == nil || !strings.HasPrefix(err.Error(), "LICENSE: ") {
			t.Errorf("licence %q: error %v, want one naming LICENSE", bad, err)
		}
		if _, err := gen(t, good, bad); err == nil || !strings.HasPrefix(err.Error(), "NOTICE: ") {
			t.Errorf("notice %q: error %v, want one naming NOTICE", bad, err)
		}
	}
}

// decode undoes the continuation encoding.
func decode(t *testing.T, block string) string {
	t.Helper()
	var b strings.Builder
	for line := range strings.SplitSeq(strings.TrimSuffix(block, "\n"), "\n") {
		rest, ok := strings.CutPrefix(line, " ")
		if !ok {
			t.Fatalf("continuation line %q does not start with a space", line)
		}
		if rest == "." {
			rest = ""
		}
		b.WriteString(rest + "\n")
	}
	return b.String()
}

// TestRepositoryFiles generates from the real LICENSE and NOTICE and takes the
// file apart again.
func TestRepositoryFiles(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	read := func(p string) []byte {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	license, notice := read(filepath.Join(root, "LICENSE")), read(filepath.Join(root, "NOTICE"))
	var runs [2][]byte
	for i := range runs {
		out := filepath.Join(t.TempDir(), "copyright")
		if err := run(filepath.Join(root, "LICENSE"), filepath.Join(root, "NOTICE"), out); err != nil {
			t.Fatal(err)
		}
		runs[i] = read(out)
	}
	if !bytes.Equal(runs[0], runs[1]) {
		t.Fatal("two runs wrote different bytes")
	}
	text := string(runs[0])

	stanzas := strings.Split(text, "\n\n")
	if len(stanzas) != 2 || !strings.HasPrefix(stanzas[0], "Format: ") || !strings.HasPrefix(stanzas[1], "Files: *\n") {
		t.Fatalf("want a header and a Files stanza apart by one empty line:\n%s", text)
	}
	if !strings.HasSuffix(text, "\n") || strings.HasSuffix(text, "\n\n") {
		t.Error("the file must end in one newline")
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(text, "\n"), "\n") {
		field, _, ok := strings.Cut(line, ":")
		isField := ok && field != "" && !strings.ContainsAny(field, " \t")
		if line != "" && !strings.HasPrefix(line, " ") && !isField {
			t.Errorf("line %q is neither a field nor a continuation", line)
		}
		if line != "" && strings.TrimSpace(line) == "" {
			t.Errorf("line of only white space %q", line)
		}
	}
	_, rest, ok := strings.Cut(stanzas[1], "\nLicense: Apache-2.0\n")
	if !ok {
		t.Fatal("no License field")
	}
	gotLicense, gotNotice, ok := strings.Cut(rest, "\nComment:\n")
	if !ok {
		t.Fatal("no Comment field after License")
	}
	if got := decode(t, gotLicense); got != string(license) {
		t.Errorf("License decodes to %d bytes, LICENSE has %d", len(got), len(license))
	}
	if got := decode(t, gotNotice); got != string(notice) {
		t.Errorf("Comment decodes to %q, want NOTICE", got)
	}
}
