package release

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// licenceFiles ship in every tarball and package.
var licenceFiles = []string{"LICENSE", "NOTICE", "THIRD_PARTY_NOTICES.md"}

// docDir is where the packages install the licence files.
const docDir = "/usr/share/doc/brigada/"

// TestReleaseWorkflowChecksLicencesBeforeSums pins the licence check's place:
// after the packages exist and before anything is checksummed, attested or
// published, and listing the artifacts without unpacking them to disk: the one
// thing read out of a package is a deb's copyright file, to stdout.
func TestReleaseWorkflowChecksLicencesBeforeSums(t *testing.T) {
	release := readRelease(t)
	marks := []string{"- name: packages\n", "- name: licence check\n", "- name: checksums\n", attestStep, "- name: publish\n"}
	last := -1
	for _, m := range marks {
		i := strings.Index(release, m)
		if i < 0 {
			t.Fatalf("release job lacks %q", strings.TrimSpace(m))
		}
		if i < last {
			t.Errorf("order must be packages < licence check < checksums < attest < publish; %q is out of place", strings.TrimSpace(m))
		}
		last = i
	}
	script := stepRun(t, release, "licence check")
	const read = `dpkg-deb --fsys-tarfile "$artifact" | tar -xOf - ./usr/share/doc/brigada/copyright`
	if n := strings.Count(script, read); n != 1 {
		t.Errorf("licence check must read the copyright file to stdout once, found %d of %q", n, read)
	}
	if !strings.Contains(script, "go run ./internal/tools/debcopyright LICENSE NOTICE") || strings.Contains(script, "stage/") {
		t.Error("licence check must generate the copyright file itself, not read the staged one")
	}
	script = strings.ReplaceAll(script, read, "")
	for _, banned := range []string{"tar -x", "dpkg-deb -x", "dpkg -i", "rpm -i", "rpm2cpio"} {
		if strings.Contains(script, banned) {
			t.Errorf("licence check must only list artifacts, found %q", banned)
		}
	}
}

// fakeRoot is a fabricated release workspace for the licence check: the root
// licence files, and a dist/ whose artifacts are text files holding what the
// stub listing tools print for them. The stub generator prints LICENSE and
// NOTICE, which is what each deb holds as its copyright file unless changed.
type fakeRoot struct {
	dir      string
	listings map[string][]string // artifact name in dist/ -> listed paths
	packaged map[string]string   // deb name -> its copyright file, if changed
}

func newFakeRoot() *fakeRoot {
	r := &fakeRoot{listings: map[string][]string{}, packaged: map[string]string{}}
	for _, a := range []string{"darwin-amd64", "darwin-arm64", "linux-amd64", "linux-arm64"} {
		r.listings["brigada-"+a+".tar.gz"] = append([]string{"brigada"}, licenceFiles...)
	}
	for _, f := range packageNames[0].files {
		l := []string{"/usr/bin/brigada"}
		for _, doc := range licenceFiles {
			l = append(l, docDir+doc)
		}
		if strings.HasSuffix(f, ".deb") {
			l = append(l, docDir+"copyright")
		}
		r.listings[f] = l
	}
	return r
}

// run writes the workspace and runs the licence check step in it, with a stub
// binary whose licenses output ends in extra, and returns the output and error.
func (r *fakeRoot) run(t *testing.T, extra string) (string, error) {
	t.Helper()
	r.dir = t.TempDir()
	dist := filepath.Join(r.dir, "dist")
	bin := filepath.Join(r.dir, "bin")
	packaged := filepath.Join(r.dir, "packaged")
	for _, d := range []string{dist, bin, packaged} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var printed strings.Builder
	for _, f := range licenceFiles {
		text := "text of " + f + "\nsecond line\n"
		writeFile(t, filepath.Join(r.dir, f), text)
		printed.WriteString("=== " + f + " ===\n" + text)
	}
	writeFile(t, filepath.Join(r.dir, "printed"), printed.String()+extra)

	for name, paths := range r.listings {
		var b strings.Builder
		for _, p := range paths {
			if strings.HasSuffix(name, ".deb") {
				// The line dpkg-deb -c prints for an nfpm package.
				b.WriteString("-rw-r--r-- root/root       283 2026-01-01 00:00 ." + p + "\n")
			} else {
				b.WriteString(p + "\n")
			}
		}
		writeFile(t, filepath.Join(dist, name), b.String())
		if strings.HasSuffix(name, ".deb") {
			text, ok := r.packaged[name]
			if !ok {
				text = "text of LICENSE\nsecond line\ntext of NOTICE\nsecond line\n"
			}
			writeFile(t, filepath.Join(packaged, name), text)
		}
	}
	stubs := map[string]string{
		// Each stub takes exactly the listing calls and the read of the
		// copyright file to stdout, so an unpacking call fails.
		filepath.Join(bin, "tar"): "#!/bin/sh\n[ \"$*\" = '-xOf - ./usr/share/doc/brigada/copyright' ] && exec cat\n" +
			"[ \"$1\" = -tzf ] || exit 64\nexec cat \"$2\"\n",
		filepath.Join(bin, "dpkg-deb"): "#!/bin/sh\n[ \"$1\" = --fsys-tarfile ] && exec cat \"packaged/${2#dist/}\"\n" +
			"[ \"$1\" = -c ] || exit 64\nexec cat \"$2\"\n",
		filepath.Join(bin, "go"):                   "#!/bin/sh\n[ \"$*\" = 'run ./internal/tools/debcopyright LICENSE NOTICE' ] || exit 64\nexec cat LICENSE NOTICE\n",
		filepath.Join(bin, "rpm"):                  "#!/bin/sh\n[ \"$1\" = -qlp ] || exit 64\nexec cat \"$2\"\n",
		filepath.Join(dist, "brigada-linux-amd64"): "#!/bin/sh\n[ \"$1\" = licenses ] || exit 64\nexec cat printed\n",
	}
	for p, s := range stubs {
		if err := testsupport.WriteExecutable(p, []byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	return runScript(t, stepRun(t, readRelease(t), "licence check"), r.dir, "PATH="+bin+":"+os.Getenv("PATH"))
}

// runScript runs a workflow step's script in dir the way the runner's default
// shell does, and returns its combined output. Each script gets its own
// temporary directory through TMPDIR, so a step's mktemp files belong to the
// test and go with its directory.
func runScript(t *testing.T, script, dir string, env ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", "-e", "-c", script)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "TMPDIR="+t.TempDir()), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func writeFile(t *testing.T, p, text string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLicenceCheckPasses(t *testing.T) {
	if out, err := newFakeRoot().run(t, ""); err != nil {
		t.Fatalf("licence check on a complete dist/: %v\n%s", err, out)
	}
}

// TestLicenceCheckNamesTheMissingFile drops one file from one artifact of each
// kind and requires a failure naming both.
func TestLicenceCheckNamesTheMissingFile(t *testing.T) {
	for _, c := range []struct{ artifact, listed, named string }{
		{"brigada-darwin-arm64.tar.gz", "NOTICE", "NOTICE"},
		{"brigada_1.0.0_arm64.deb", docDir + "LICENSE", docDir + "LICENSE"},
		{"brigada-1.0.0-1.x86_64.rpm", docDir + "THIRD_PARTY_NOTICES.md", docDir + "THIRD_PARTY_NOTICES.md"},
	} {
		r := newFakeRoot()
		r.listings[c.artifact] = slices.DeleteFunc(r.listings[c.artifact], func(p string) bool { return p == c.listed })
		out, err := r.run(t, "")
		if err == nil {
			t.Errorf("%s without %s: licence check passed\n%s", c.artifact, c.listed, out)
		}
		want := "licence check: dist/" + c.artifact + " is missing " + c.named + "\n"
		if out != want {
			t.Errorf("%s without %s: output %q, want %q", c.artifact, c.listed, out, want)
		}
	}
}

func TestLicenceCheckWantsTheDebCopyrightFile(t *testing.T) {
	const deb, file = "brigada_1.0.0_arm64.deb", docDir + "copyright"
	missing := newFakeRoot()
	missing.listings[deb] = slices.DeleteFunc(missing.listings[deb], func(p string) bool { return p == file })
	differs := newFakeRoot()
	differs.packaged[deb] = "another text\n"
	for _, c := range []struct {
		root *fakeRoot
		want string
	}{
		{missing, "licence check: dist/" + deb + " is missing " + file + "\n"},
		{differs, "licence check: dist/" + deb + ": copyright differs from the one generated from LICENSE and NOTICE\n"},
	} {
		out, err := c.root.run(t, "")
		if err == nil || out != c.want {
			t.Errorf("error %v, output %q, want a failure printing %q", err, out, c.want)
		}
	}
}

// A tarball holding a licence file only below a directory does not have it at
// the archive root.
func TestLicenceCheckWantsTarballFilesAtRoot(t *testing.T) {
	r := newFakeRoot()
	r.listings["brigada-linux-amd64.tar.gz"] = []string{"brigada", "doc/LICENSE", "NOTICE", "THIRD_PARTY_NOTICES.md"}
	out, err := r.run(t, "")
	if err == nil || !strings.Contains(out, "dist/brigada-linux-amd64.tar.gz is missing LICENSE\n") {
		t.Errorf("licence file below a directory: error %v, output %q", err, out)
	}
}

func TestLicenceCheckRejectsOtherBinaryOutput(t *testing.T) {
	out, err := newFakeRoot().run(t, "one line too many\n")
	if err == nil {
		t.Fatalf("licence check passed a binary printing other texts\n%s", out)
	}
	if !strings.Contains(out, "dist/brigada-linux-amd64 licenses differs") {
		t.Errorf("output does not name the binary: %q", out)
	}
}

// tarLine returns the build step's command that writes a tarball, from its
// `tar -C stage` through the end of the gzip line.
func tarLine(t *testing.T) string {
	t.Helper()
	build := stepRun(t, readRelease(t), "build")
	i := strings.Index(build, "tar -C stage ")
	if i < 0 {
		t.Fatal("build step has no `tar -C stage` command")
	}
	j := strings.Index(build[i:], "| gzip -n > ")
	if j < 0 {
		t.Fatal("build step's tar command does not pipe into gzip -n")
	}
	end := i + j + strings.Index(build[i+j:], "\n")
	return "set -euo pipefail\n" + build[i:end] + "\n"
}

// needGNUTar skips where tar lacks --sort, as on macOS: the release builds on
// Linux.
func needGNUTar(t *testing.T) {
	t.Helper()
	out, err := exec.Command("tar", "--version").Output()
	if err != nil || !strings.Contains(string(out), "GNU tar") {
		t.Skip("tar is not GNU tar")
	}
}

// buildTarball fills dir/stage as the build step does, stamped with mtime, runs
// the build step's tar line and returns the tarball's path.
func buildTarball(t *testing.T, dir string, mtime time.Time) string {
	t.Helper()
	for _, d := range []string{"stage", "dist"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range append([]string{"brigada"}, licenceFiles...) {
		p := filepath.Join(dir, "stage", f)
		writeFile(t, p, "content of "+f+"\n")
		mode := os.FileMode(0o644)
		if f == "brigada" {
			mode = 0o755
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := runScript(t, tarLine(t), dir, "name=brigada-linux-amd64"); err != nil {
		t.Fatalf("tar line: %v\n%s", err, out)
	}
	return filepath.Join(dir, "dist", "brigada-linux-amd64.tar.gz")
}

// TestTarballIsReproducible runs the build step's tar line twice over the same
// contents with different file times, and requires identical bytes and the
// exact members and modes.
func TestTarballIsReproducible(t *testing.T) {
	needGNUTar(t)
	first := buildTarball(t, t.TempDir(), time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC))
	second := buildTarball(t, t.TempDir(), time.Date(2020, 12, 11, 10, 9, 8, 0, time.UTC))
	a, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Errorf("two runs of the tar line wrote different tarballs (%d and %d bytes)", len(a), len(b))
	}

	out, err := exec.Command("tar", "-tzvf", first).Output()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Fields(l)
		got = append(got, f[0]+" "+f[len(f)-1])
	}
	want := []string{
		"-rwxr-xr-x brigada",
		"-rw-r--r-- LICENSE",
		"-rw-r--r-- NOTICE",
		"-rw-r--r-- THIRD_PARTY_NOTICES.md",
	}
	if !slices.Equal(got, want) {
		t.Errorf("tarball lists %q, want %q", got, want)
	}
}

// TestNfpmPackagesCarryLicenceFiles builds the deb and rpm with the real nfpm,
// when it is installed, and reads each package's own file list. Where the real
// dpkg-deb and GNU tar are present it also runs the licence check over them, so
// the step's parsing is held to what those tools print.
func TestNfpmPackagesCarryLicenceFiles(t *testing.T) {
	nfpm, err := exec.LookPath("nfpm")
	if err != nil {
		t.Skip("nfpm is not on PATH")
	}
	root := t.TempDir()
	dist := filepath.Join(root, "dist")
	if err := os.Mkdir(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range append([]string{".nfpm.yaml"}, licenceFiles...) {
		raw, err := os.ReadFile(filepath.Join("..", "..", f))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(root, f), string(raw))
	}
	repo, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	gotool, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "stage"), 0o755); err != nil {
		t.Fatal(err)
	}
	generator := exec.Command(gotool, "run", "./internal/tools/debcopyright", "-o", filepath.Join(root, "stage", "copyright"),
		filepath.Join(root, "LICENSE"), filepath.Join(root, "NOTICE"))
	generator.Dir = repo
	if out, err := generator.CombinedOutput(); err != nil {
		t.Fatalf("debcopyright: %v\n%s", err, out)
	}
	// A stub binary printing what the check expects.
	stub := "#!/bin/sh\nfor f in LICENSE NOTICE THIRD_PARTY_NOTICES.md; do printf '=== %s ===\\n' \"$f\"; cat \"$f\"; done\n"
	if err := testsupport.WriteExecutable(filepath.Join(dist, "brigada-linux-amd64"), []byte(stub)); err != nil {
		t.Fatal(err)
	}
	listings := map[string][]string{}
	for packager, list := range map[string]func(*testing.T, string) []string{"deb": debFiles, "rpm": rpmFiles} {
		cmd := exec.Command(nfpm, "package", "--config", ".nfpm.yaml", "--packager", packager, "--target", "dist/")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "ARCH=amd64", "VERSION=1.0.0", "PRERELEASE=")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("nfpm %s: %v\n%s", packager, err, out)
		}
		made, err := filepath.Glob(filepath.Join(dist, "*."+packager))
		if err != nil || len(made) != 1 {
			t.Fatalf("nfpm wrote %q (%v), want one .%s", made, err, packager)
		}
		files := list(t, made[0])
		for _, f := range licenceFiles {
			if !slices.Contains(files, docDir+f) {
				t.Errorf("%s lacks %s: %q", filepath.Base(made[0]), docDir+f, files)
			}
		}
		// Once in the deb, so nfpm adds none of its own, and not in the rpm.
		want := map[string]int{"deb": 1, "rpm": 0}[packager]
		n := 0
		for _, f := range files {
			if f == docDir+"copyright" {
				n++
			}
		}
		if n != want {
			t.Errorf("%s lists %scopyright %d times, want %d: %q", filepath.Base(made[0]), docDir, n, want, files)
		}
		listings[packager] = files
	}

	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		return
	}
	if out, err := exec.Command("tar", "--version").Output(); err != nil || !strings.Contains(string(out), "GNU tar") {
		return
	}
	buildTarball(t, root, time.Now())
	// rpm may be absent, and the step would then try to install it: a stub
	// prints the list read from the package above.
	bin := t.TempDir()
	writeFile(t, filepath.Join(bin, "files"), strings.Join(listings["rpm"], "\n")+"\n")
	rpm := "#!/bin/sh\nexec cat \"" + filepath.Join(bin, "files") + "\"\n"
	if err := testsupport.WriteExecutable(filepath.Join(bin, "rpm"), []byte(rpm)); err != nil {
		t.Fatal(err)
	}
	// The step generates the copyright file from the root it runs in; the
	// generator's source is in the repository.
	goStub := "#!/bin/sh\n[ \"$*\" = 'run ./internal/tools/debcopyright LICENSE NOTICE' ] || exit 64\n" +
		"exec \"" + gotool + "\" -C \"" + repo + "\" run ./internal/tools/debcopyright \"$PWD/LICENSE\" \"$PWD/NOTICE\"\n"
	if err := testsupport.WriteExecutable(filepath.Join(bin, "go"), []byte(goStub)); err != nil {
		t.Fatal(err)
	}
	script := stepRun(t, readRelease(t), "licence check")
	if out, err := runScript(t, script, root, "PATH="+bin+":"+os.Getenv("PATH")); err != nil {
		t.Errorf("licence check on real artifacts: %v\n%s", err, out)
	}
}

// debFiles returns the paths in a .deb's data.tar.gz. A .deb is an ar archive:
// an 8-byte magic, then members with a 60-byte header holding the name and size.
func debFiles(t *testing.T, p string) []string {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	for off := 8; off+60 <= len(raw); {
		name := strings.TrimRight(string(raw[off:off+16]), " /")
		size, err := strconv.Atoi(strings.TrimSpace(string(raw[off+48 : off+58])))
		if err != nil {
			t.Fatal(err)
		}
		off += 60
		if name != "data.tar.gz" {
			off += size + size%2
			continue
		}
		gz, err := gzip.NewReader(bytes.NewReader(raw[off : off+size]))
		if err != nil {
			t.Fatal(err)
		}
		var files []string
		for tr := tar.NewReader(gz); ; {
			h, err := tr.Next()
			if err == io.EOF {
				return files
			}
			if err != nil {
				t.Fatal(err)
			}
			if h.Typeflag == tar.TypeReg {
				files = append(files, path.Join("/", h.Name))
			}
		}
	}
	t.Fatalf("%s has no data.tar.gz", p)
	return nil
}

// rpmFiles returns the paths in a .rpm's header, read here because the rpm
// tool is often absent. After a 96-byte lead come the signature header, padded
// to 8 bytes, and the main header; each is a magic, an index of
// (tag, type, offset, count) entries and a data store.
func rpmFiles(t *testing.T, p string) []string {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	be := func(off int) int { return int(binary.BigEndian.Uint32(raw[off:])) }
	const dirIndexes, baseNames, dirNames = 1116, 1117, 1118
	off := 96
	off += 16 + 16*be(off+8) + be(off+12)
	off = (off + 7) &^ 7
	count := be(off + 8)
	store := off + 16 + 16*count
	entries := map[int][2]int{} // tag -> offset in the store, item count
	for i := range count {
		e := off + 16 + 16*i
		entries[be(e)] = [2]int{be(e + 8), be(e + 12)}
	}
	texts := func(tag int) []string {
		e := entries[tag]
		parts := strings.SplitN(string(raw[store+e[0]:]), "\x00", e[1]+1)
		return parts[:e[1]]
	}
	dirs, bases := texts(dirNames), texts(baseNames)
	var files []string
	for i, base := range bases {
		files = append(files, dirs[be(store+entries[dirIndexes][0]+4*i)]+base)
	}
	return files
}
