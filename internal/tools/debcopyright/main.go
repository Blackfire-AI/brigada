// Command debcopyright writes the deb's /usr/share/doc/brigada/copyright, in
// Debian's machine-readable copyright format 1.0, from LICENSE and NOTICE.
//
//	go run ./internal/tools/debcopyright [-o PATH] LICENSE NOTICE
//
// The holder is the one NOTICE line starting with "Copyright ". Both files are
// copied in whole, so each decodes back to its own bytes; input that would not
// is refused.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"
)

const header = `Format: https://www.debian.org/doc/packaging-manuals/copyright-format/1.0/
Upstream-Name: brigada
Source: https://github.com/Blackfire-AI/brigada
Comment:
 The brigada binary also contains third-party code under other licences.
 Their notices are in /usr/share/doc/brigada/THIRD_PARTY_NOTICES.md and in the
 output of the command "brigada licenses", which prints all the licence texts
 even where /usr/share/doc is not unpacked.
`

func main() {
	out := flag.String("o", "", "write to this path instead of stdout")
	flag.Parse()
	if flag.NArg() != 2 {
		fmt.Fprintln(os.Stderr, "usage: debcopyright [-o PATH] LICENSE NOTICE")
		os.Exit(2)
	}
	if err := run(flag.Arg(0), flag.Arg(1), *out); err != nil {
		fmt.Fprintln(os.Stderr, "debcopyright:", err)
		os.Exit(1)
	}
}

func run(licensePath, noticePath, out string) error {
	license, err := os.ReadFile(licensePath)
	if err != nil {
		return err
	}
	notice, err := os.ReadFile(noticePath)
	if err != nil {
		return err
	}
	text, err := generate(licensePath, license, noticePath, notice)
	if err != nil {
		return err
	}
	if out == "" {
		_, err = os.Stdout.Write(text)
		return err
	}
	return os.WriteFile(out, text, 0o644)
}

// generate returns the copyright file: the header stanza, an empty line and the
// one Files stanza. The names are used in errors.
func generate(licenseName string, license []byte, noticeName string, notice []byte) ([]byte, error) {
	licenseText, err := continuation(licenseName, license)
	if err != nil {
		return nil, err
	}
	noticeText, err := continuation(noticeName, notice)
	if err != nil {
		return nil, err
	}
	who, err := holder(noticeName, string(notice))
	if err != nil {
		return nil, err
	}
	return []byte(header + "\nFiles: *\nCopyright: " + who + "\nLicense: Apache-2.0\n" +
		licenseText + "Comment:\n" + noticeText), nil
}

// holder returns what follows "Copyright " on the only line of notice that
// starts with it.
func holder(name, notice string) (string, error) {
	var found []string
	for line := range strings.SplitSeq(notice, "\n") {
		if rest, ok := strings.CutPrefix(line, "Copyright "); ok {
			found = append(found, rest)
		}
	}
	if len(found) != 1 {
		return "", fmt.Errorf("%s: want exactly one line starting with %q, found %d", name, "Copyright ", len(found))
	}
	if strings.TrimSpace(found[0]) == "" {
		return "", fmt.Errorf("%s: the copyright line names no holder", name)
	}
	return found[0], nil
}

// continuation encodes a file as the continuation lines of a field: each line
// after one space, an empty line as " .".
func continuation(name string, data []byte) (string, error) {
	refuse := func(why string) (string, error) {
		return "", errors.New(name + ": " + why)
	}
	switch {
	case bytes.IndexByte(data, '\r') >= 0:
		return refuse("has a CR byte")
	case !utf8.Valid(data):
		return refuse("is not valid UTF-8")
	case !bytes.HasSuffix(data, []byte("\n")):
		return refuse("has no final newline")
	}
	var b strings.Builder
	for line := range strings.SplitSeq(strings.TrimSuffix(string(data), "\n"), "\n") {
		switch {
		case line == "":
			line = "."
		case line == ".":
			return refuse(`has a line that is exactly "."`)
		case strings.TrimSpace(line) == "":
			// Parsers may read such a line as the end of the stanza.
			return refuse("has a line of only white space")
		}
		b.WriteString(" " + line + "\n")
	}
	return b.String(), nil
}
