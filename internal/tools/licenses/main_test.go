package main

import (
	"bytes"
	"flag"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-licenses/licenses"
)

var update = flag.Bool("update", false, "rewrite the golden THIRD_PARTY_NOTICES.md")

// TestThirdPartyNoticesGolden keeps the checked-in THIRD_PARTY_NOTICES.md
// in step with the dependency tree: it regenerates the file through
// go-licenses and compares it against the golden at the repository
// root. Rewrite the golden with:
//
//	go test ./internal/tools/licenses -run TestThirdPartyNoticesGolden -update
func TestThirdPartyNoticesGolden(t *testing.T) {
	golden, err := filepath.Abs(filepath.Join("..", "..", "..", "THIRD_PARTY_NOTICES.md"))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := run(&buf); err != nil {
		t.Fatal(err)
	}
	if *update {
		if err := os.WriteFile(golden, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Error("THIRD_PARTY_NOTICES.md is stale; regenerate with: go test ./internal/tools/licenses -run TestThirdPartyNoticesGolden -update")
	}
}

// TestToolchainEntry checks the generated toolchain entry: its heading
// carries no version, it names BSD-3-Clause, and its text is the GOROOT
// LICENSE of the toolchain running the test.
func TestToolchainEntry(t *testing.T) {
	classifier, err := licenses.NewClassifier(confidenceThreshold)
	if err != nil {
		t.Fatal(err)
	}
	lib, err := toolchainLibrary(classifier)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := renderNotices(&buf, []libraryData{lib}); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "\n## "+toolchainName+"\n") {
		t.Errorf("notices lack the versionless heading %q", toolchainName)
	}
	if !strings.Contains(out, "Licence: BSD-3-Clause") {
		t.Error("toolchain entry does not name BSD-3-Clause")
	}
	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(goroot)), "LICENSE"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimRight(string(raw), "\n") + "\n"
	if !strings.Contains(out, want) {
		t.Error("toolchain licence text differs from the GOROOT LICENSE")
	}
}

// restoreMPLSources returns mplSources to what it held before the test's
// test-local mappings.
func restoreMPLSources(t *testing.T) {
	t.Helper()
	saved := maps.Clone(mplSources)
	t.Cleanup(func() { mplSources = saved })
}

// TestMPLSourceLine checks that every MPL-2.0 entry renders a Source
// line after its Licence line, pointing at the upstream tag of its
// exact version.
func TestMPLSourceLine(t *testing.T) {
	restoreMPLSources(t)
	mplSources["example.com/mplone"] = "https://example.com/mplone-repo"
	mplSources["example.com/mpltwo"] = "https://example.com/mpltwo-repo"
	data := []libraryData{
		{Name: "example.com/mplone", Version: "v1.2.3", Licences: []licenceBlock{{LicenseName: "MPL-2.0", LicenseText: "text\n"}}},
		{Name: "example.com/mpltwo", Version: "v2.0.0", Licences: []licenceBlock{{LicenseName: "MPL-2.0", LicenseText: "text\n"}}},
	}
	if err := addMPLSources(data); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := renderNotices(&buf, data); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Licence: MPL-2.0\nSource: https://example.com/mplone-repo/tree/v1.2.3\n",
		"Licence: MPL-2.0\nSource: https://example.com/mpltwo-repo/tree/v2.0.0\n",
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("notices lack %q", want)
		}
	}
}

// TestMPLSourceMissing checks the generator refuses an MPL-2.0 module
// with no mapped source repository, naming the module.
func TestMPLSourceMissing(t *testing.T) {
	data := []libraryData{
		{Name: "example.com/unmapped", Version: "v1.0.0", Licences: []licenceBlock{{LicenseName: "MPL-2.0"}}},
	}
	err := addMPLSources(data)
	if err == nil || !strings.Contains(err.Error(), "example.com/unmapped") {
		t.Fatalf("want an error naming example.com/unmapped, got %v", err)
	}
}

// TestMPLSourcePseudoVersion checks the generator refuses a mapped
// MPL-2.0 module at a pseudo-version, which has no upstream tag to
// link, naming the module and version.
func TestMPLSourcePseudoVersion(t *testing.T) {
	const version = "v0.11.2-0.20240102030405-abcdef123456"
	restoreMPLSources(t)
	mplSources["example.com/pseudo"] = "https://example.com/pseudo-repo"
	data := []libraryData{
		{Name: "example.com/pseudo", Version: version, Licences: []licenceBlock{{LicenseName: "MPL-2.0"}}},
	}
	err := addMPLSources(data)
	if err == nil || !strings.Contains(err.Error(), "example.com/pseudo") || !strings.Contains(err.Error(), version) {
		t.Fatalf("want an error naming example.com/pseudo and %s, got %v", version, err)
	}
}

// TestToolchainLicenceRefused checks the toolchain check fails, naming
// the file, for a LICENSE that is not BSD-3-Clause.
func TestToolchainLicenceRefused(t *testing.T) {
	classifier, err := licenses.NewClassifier(confidenceThreshold)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "LICENSE")
	mit := `MIT License

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
`
	if err := os.WriteFile(path, []byte(mit), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = toolchainBlock(classifier, path)
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("want an error naming %s, got %v", path, err)
	}
}
