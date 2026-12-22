package harnesshome

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// ownCache points the user cache directory at a fresh one for one
// test, so the tests share no harness home. It returns the cache.
func ownCache(t *testing.T) string {
	t.Helper()
	return testsupport.OwnCacheDir(t, t.TempDir())
}

// userHome stands in for the home directory of the user: the targets of
// the links live there, and Ensure must leave it as it found it.
type userHome struct {
	t    *testing.T
	root string
}

func newUserHome(t *testing.T) userHome {
	return userHome{t, t.TempDir()}
}

// path is the absolute path of rel below the home.
func (h userHome) path(rel string) string {
	return filepath.Join(h.root, filepath.FromSlash(rel))
}

// dir makes a directory below the home and returns its path.
func (h userHome) dir(rel string) string {
	h.t.Helper()
	path := h.path(rel)
	if err := os.MkdirAll(path, 0o700); err != nil {
		h.t.Fatal(err)
	}
	return path
}

// file writes a file below the home, its directories made, and returns
// its path.
func (h userHome) file(rel, content string) string {
	h.t.Helper()
	path := h.path(rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		h.t.Fatal(err)
	}
	return path
}

// remove deletes the file at path.
func (h userHome) remove(path string) {
	h.t.Helper()
	if err := os.Remove(path); err != nil {
		h.t.Fatal(err)
	}
}

// tree lists everything below root: each entry's path, mode, size and
// modification time, so that a change to any of them shows.
func tree(t *testing.T, root string) []string {
	t.Helper()
	var entries []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		entries = append(entries, fmt.Sprintf("%s %v %d %s", filepath.ToSlash(rel), info.Mode(), info.Size(), info.ModTime()))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(entries)
	return entries
}

// entry is what is at path now, for a later look to find the same.
func entry(t *testing.T, path string) fs.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// readDirNames returns the names below dir, sorted.
func readDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names
}

// mustEnsure is Ensure for a call that must succeed; it returns dir.
func mustEnsure(t *testing.T, harness string, links Links) string {
	t.Helper()
	dir, err := Ensure(harness, links)
	if err != nil {
		t.Fatalf("Ensure(%s, %v): %v", harness, links, err)
	}
	return dir
}

// assertLink: path is a symbolic link to target.
func assertLink(t *testing.T, path, target string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Errorf("%s: %v, want a link to %s", path, err, target)
		return
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("%s is a %v, want a link to %s", path, info.Mode().Type(), target)
		return
	}
	if got, err := os.Readlink(path); err != nil || got != target {
		t.Errorf("%s links to %q (%v), want %s", path, got, err, target)
	}
}

// assertAbsent: nothing is at path.
func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if info, err := os.Lstat(path); err == nil {
		t.Errorf("%s is a %v, want nothing there", path, info.Mode().Type())
	} else if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s: %v", path, err)
	}
}

// assertFile: path is a regular file, a link followed, holding content.
func assertFile(t *testing.T, path, content string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Errorf("%s: %v", path, err)
		return
	}
	if string(data) != content {
		t.Errorf("%s holds %q, want %q", path, data, content)
	}
}

// assertDirectory: path is a directory and no link.
func assertDirectory(t *testing.T, path string) {
	t.Helper()
	if info, err := os.Lstat(path); err != nil || !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		var got any = info
		if info != nil {
			got = info.Mode()
		}
		t.Errorf("%s is %v (%v), want a directory that is no link", path, got, err)
	}
}

// writeFile writes a file with its directories made.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// replaceLink puts a link to target at path without a moment at which
// nothing is there, the way Ensure replaces one.
func replaceLink(t *testing.T, path, target string) {
	t.Helper()
	tmp := path + ".planted"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Symlink(target, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// TestEnsureDirectoryAndMode: dir is below the user cache directory, a
// directory that is no link and has mode 0700 at every level brigada
// made, the same at every call, and each harness has one of its own.
func TestEnsureDirectoryAndMode(t *testing.T) {
	cache := ownCache(t)
	dir, err := Ensure("claude", nil)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(cache, "brigada", "harness-home", "claude")
	if dir != want {
		t.Fatalf("Ensure returned %s, want %s", dir, want)
	}
	for _, level := range []string{
		"brigada",
		filepath.Join("brigada", "harness-home"),
		filepath.Join("brigada", "harness-home", "claude"),
	} {
		path := filepath.Join(cache, level)
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
			t.Errorf("%s has mode %v, want a directory that is no link, with mode 0700", path, info.Mode())
		}
	}
	// A later job finds the same directory.
	if again, err := Ensure("claude", nil); err != nil || again != dir {
		t.Errorf("a second Ensure returned %s, %v; want %s", again, err, dir)
	}
	// Each harness has a directory of its own.
	if other := mustEnsure(t, "kimi", nil); other != filepath.Join(cache, "brigada", "harness-home", "kimi") {
		t.Errorf("kimi's directory is %s", other)
	}
}

// TestEnsureLinkWhileTargetExists: a link is present exactly while its
// target exists, leads to the user's own file, and the user's home is
// left as it was.
func TestEnsureLinkWhileTargetExists(t *testing.T) {
	ownCache(t)
	home := newUserHome(t)
	signin := home.path(".claude/.credentials.json")
	sessions := home.path(".claude/projects")
	links := Links{".credentials.json": signin, "projects": sessions}

	// The user has not signed in yet: no link, to a file or to a directory.
	dir := mustEnsure(t, "claude", links)
	for name := range links {
		assertAbsent(t, filepath.Join(dir, name))
	}

	// The user signs in and keeps a session: both targets exist.
	home.file(".claude/.credentials.json", "sign-in")
	home.file(".claude/projects/p/one.jsonl", "session")
	before := tree(t, home.root)
	mustEnsure(t, "claude", links)
	for name, target := range links {
		assertLink(t, filepath.Join(dir, name), target)
	}
	// Reading through a link reads the user's own file: nothing is copied.
	assertFile(t, filepath.Join(dir, ".credentials.json"), "sign-in")
	assertFile(t, filepath.Join(dir, "projects", "p", "one.jsonl"), "session")
	if after := tree(t, home.root); !slices.Equal(after, before) {
		t.Errorf("the user's home changed:\n %v\n %v", before, after)
	}

	// The user signs out: the link to the sign-in goes, the other stays.
	home.remove(signin)
	mustEnsure(t, "claude", links)
	assertAbsent(t, filepath.Join(dir, ".credentials.json"))
	assertLink(t, filepath.Join(dir, "projects"), sessions)
}

// TestEnsureReplacesStaleLink: a link that leads elsewhere is replaced
// by one to the target, as a whole: a job's CLI reading beside a
// replacing Ensure never finds no link. A file in the place of the link
// gives way to it too.
func TestEnsureReplacesStaleLink(t *testing.T) {
	ownCache(t)
	home := newUserHome(t)
	signin := home.path(".claude/.credentials.json")
	elsewhere := home.file(".claude/moved.json", "moved")
	links := Links{".credentials.json": signin}
	dir := mustEnsure(t, "claude", links)
	link := filepath.Join(dir, ".credentials.json")

	// A link left from a sign-in kept elsewhere.
	replaceLink(t, link, elsewhere)
	home.file(".claude/.credentials.json", "sign-in")
	mustEnsure(t, "claude", links)
	assertLink(t, link, signin)

	// While a job's CLI reads the sign-in, other jobs' Ensure replace
	// the link again and again: the reader finds a link every time.
	stop := make(chan struct{})
	missing := make(chan int, 1)
	go func() {
		n := 0
		for {
			select {
			case <-stop:
				missing <- n
				return
			default:
			}
			if _, err := os.Readlink(link); errors.Is(err, fs.ErrNotExist) {
				n++
			}
		}
	}()
	func() {
		// The reader stops with the loop, also when a call inside ends the test.
		defer func() {
			close(stop)
			if n := <-missing; n != 0 {
				t.Errorf("%d reads beside a replacing Ensure found no link", n)
			}
		}()
		for range 100 {
			replaceLink(t, link, elsewhere)
			mustEnsure(t, "claude", links)
		}
	}()

	// A file in the place of the link.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	writeFile(t, link, "old")
	mustEnsure(t, "claude", links)
	assertLink(t, link, signin)
	assertFile(t, link, "sign-in")
}

// TestEnsureRemovesLinkWhenTargetGone: once the target is gone the link
// goes; a link of the user's that leads nowhere counts as a target that
// does not exist, and one that leads to a file is followed.
func TestEnsureRemovesLinkWhenTargetGone(t *testing.T) {
	ownCache(t)
	home := newUserHome(t)
	signin := home.file(".claude/.credentials.json", "sign-in")
	links := Links{".credentials.json": signin}
	dir := mustEnsure(t, "claude", links)
	link := filepath.Join(dir, ".credentials.json")
	assertLink(t, link, signin)

	// The user signs out.
	home.remove(signin)
	mustEnsure(t, "claude", links)
	assertAbsent(t, link)
	// There is nothing to do about it again.
	mustEnsure(t, "claude", links)
	assertAbsent(t, link)

	// The user's own link to a sign-in that is gone.
	if err := os.Symlink(home.path(".claude/gone.json"), signin); err != nil {
		t.Fatal(err)
	}
	mustEnsure(t, "claude", links)
	assertAbsent(t, link)

	// The user's link to a file elsewhere is a target that exists.
	home.remove(signin)
	other := home.file(".claude/elsewhere.json", "elsewhere")
	if err := os.Symlink(other, signin); err != nil {
		t.Fatal(err)
	}
	mustEnsure(t, "claude", links)
	assertLink(t, link, signin)
	assertFile(t, link, "elsewhere")
}

// TestEnsureRefusesHarnessName: a name outside [a-z0-9-]+ and a link
// that is no one name under the directory or to no absolute path are
// refused by name, and nothing is made for them.
func TestEnsureRefusesHarnessName(t *testing.T) {
	cache := ownCache(t)
	for _, name := range []string{"", "Claude", "claude code", "claude/code", "claude.toml", "claude_code", "claude\n", ".", ".."} {
		dir, err := Ensure(name, nil)
		if err == nil || dir != "" {
			t.Errorf("Ensure(%q) = %s, %v; want a refusal and no directory", name, dir, err)
		} else if !strings.Contains(err.Error(), fmt.Sprintf("%q", name)) {
			t.Errorf("Ensure(%q): %v, want the name in the error", name, err)
		}
	}
	for _, links := range []Links{
		{"a/b": filepath.Join(cache, "a")},
		{"": cache},
		{".": cache},
		{"..": cache},
		{"signin": "relative/sign-in"},
		{"signin": ""},
	} {
		if dir, err := Ensure("claude", links); err == nil || dir != "" {
			t.Errorf("Ensure(claude, %v) = %s, %v; want a refusal and no directory", links, dir, err)
		}
	}
	if entries, err := os.ReadDir(cache); err != nil || len(entries) != 0 {
		t.Errorf("a refused Ensure left %v below the cache directory (%v)", entries, err)
	}
	mustEnsure(t, "claude", nil)
}

// TestEnsureRefusesSymlinkedDirectory: a symbolic link, or a file,
// where the directory belongs is refused by its path, and nothing is
// written through it.
func TestEnsureRefusesSymlinkedDirectory(t *testing.T) {
	cache := ownCache(t)
	home := newUserHome(t)
	signin := home.file(".claude/.credentials.json", "sign-in")
	links := Links{".credentials.json": signin}
	// Another directory stands where the harness's belongs.
	real := t.TempDir()
	homes := filepath.Join(cache, "brigada", "harness-home")
	if err := os.MkdirAll(homes, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(homes, "claude")
	if err := os.Symlink(real, dir); err != nil {
		t.Fatal(err)
	}
	if got, err := Ensure("claude", links); err == nil || got != "" || !strings.Contains(err.Error(), dir) {
		t.Errorf("Ensure under a link = %s, %v; want a refusal naming %s", got, err, dir)
	}
	if entries, err := os.ReadDir(real); err != nil || len(entries) != 0 {
		t.Errorf("the refused Ensure wrote %v through the link (%v)", entries, err)
	}
	// A file where the directory belongs.
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "not a directory")
	if got, err := Ensure("claude", nil); err == nil || got != "" || !strings.Contains(err.Error(), dir) {
		t.Errorf("Ensure on a file = %s, %v; want a refusal naming %s", got, err, dir)
	}
}

// TestEnsureReplacesDirectoryWithLink: a directory a job's CLI made at
// a link's name while the target was absent gives way, with its
// contents, to the link once the target exists.
func TestEnsureReplacesDirectoryWithLink(t *testing.T) {
	ownCache(t)
	home := newUserHome(t)
	sessions := home.path(".kimi/sessions")
	links := Links{"sessions": sessions}

	// The user has no sessions yet: no link is made, and a job's CLI
	// keeps the sessions of brigada's own in a directory of that name.
	dir := mustEnsure(t, "kimi", links)
	store := filepath.Join(dir, "sessions")
	writeFile(t, filepath.Join(store, "p", "one.jsonl"), "a job's session")

	// The user runs a session of their own.
	home.file(".kimi/sessions/old.jsonl", "the user's session")
	mustEnsure(t, "kimi", links)
	assertLink(t, store, sessions)
	// The directory is gone with its contents; the user's sessions show.
	if names := readDirNames(t, store); !slices.Equal(names, []string{"old.jsonl"}) {
		t.Errorf("below the link to the sessions are %v, want the user's sessions only", names)
	}
	assertAbsent(t, filepath.Join(store, "p"))
	assertFile(t, filepath.Join(store, "old.jsonl"), "the user's session")
}

// TestEnsureLeavesDirectoryWhileTargetAbsent: while the target is
// absent, a file or a directory a job's CLI keeps at the link's name is
// left as it is, and no link is made.
func TestEnsureLeavesDirectoryWhileTargetAbsent(t *testing.T) {
	ownCache(t)
	home := newUserHome(t)
	links := Links{
		"sessions":    home.path(".kimi/sessions"),
		"config.toml": home.path(".kimi/config.toml"),
	}
	dir := mustEnsure(t, "kimi", links)
	// A job's CLI made a session store and a file at the names.
	store := filepath.Join(dir, "sessions")
	writeFile(t, filepath.Join(store, "p", "one.jsonl"), "a job's session")
	writeFile(t, filepath.Join(dir, "config.toml"), "the CLI's own")
	before := tree(t, dir)

	// Another job starts before the user's files appear.
	if again, err := Ensure("kimi", links); err != nil || again != dir {
		t.Fatalf("the second Ensure = %s, %v; want %s", again, err, dir)
	}
	if after := tree(t, dir); !slices.Equal(after, before) {
		t.Errorf("the second Ensure changed the directory:\n %v\n %v", before, after)
	}
	assertDirectory(t, store)
	assertFile(t, filepath.Join(store, "p", "one.jsonl"), "a job's session")
	assertFile(t, filepath.Join(dir, "config.toml"), "the CLI's own")
}

// TestEnsureLeavesUnnamedEntries: an entry below dir at a name the
// links do not name is neither removed, moved nor rewritten by a later
// Ensure, whatever the targets do between the calls.
func TestEnsureLeavesUnnamedEntries(t *testing.T) {
	ownCache(t)
	home := newUserHome(t)
	signin := home.file(".claude/.credentials.json", "sign-in") // gone before the second call
	sessions := home.path(".kimi/sessions")                     // there before the second call
	links := Links{".credentials.json": signin, "sessions": sessions}
	dir := mustEnsure(t, "claude", links)
	assertLink(t, filepath.Join(dir, ".credentials.json"), signin)
	assertAbsent(t, filepath.Join(dir, "sessions"))

	// Between the jobs an adapter writes a config of brigada's own and
	// a job's CLI keeps its sessions: names the links do not name.
	planted := map[string]string{
		"config.toml":                     "model = \"kimi-k2\"",
		"policy.toml":                     "allow = []",
		filepath.Join("store", "a.jsonl"): "a job's session",
		filepath.Join("store", "b.jsonl"): "another session",
	}
	was := map[string]fs.FileInfo{}
	for name, content := range planted {
		path := filepath.Join(dir, name)
		writeFile(t, path, content)
		was[path] = entry(t, path)
	}
	store := filepath.Join(dir, "store")
	was[store] = entry(t, store)
	before := tree(t, store)

	// The user's sign-in is withdrawn, and their session store appears.
	home.remove(signin)
	home.file(".kimi/sessions/old.jsonl", "the user's session")
	mustEnsure(t, "claude", links)

	// The planted entries are the ones they were, with their content.
	for path, then := range was {
		if !os.SameFile(then, entry(t, path)) {
			t.Errorf("%s is not the entry it was", path)
		}
	}
	for name, content := range planted {
		assertFile(t, filepath.Join(dir, name), content)
	}
	assertDirectory(t, filepath.Join(dir, "store"))
	if after := tree(t, filepath.Join(dir, "store")); !slices.Equal(after, before) {
		t.Errorf("the second Ensure changed the job's session store:\n %v\n %v", before, after)
	}
	// The links follow their targets.
	assertAbsent(t, filepath.Join(dir, ".credentials.json"))
	assertLink(t, filepath.Join(dir, "sessions"), sessions)
}

// TestEnsureNamesTheDirectoryItCannotRemove: when the directory in the
// place of a link cannot be removed, Ensure fails and names it.
func TestEnsureNamesTheDirectoryItCannotRemove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	ownCache(t)
	home := newUserHome(t)
	sessions := home.path(".kimi/sessions")
	links := Links{"sessions": sessions}
	dir := mustEnsure(t, "kimi", links)
	store := filepath.Join(dir, "sessions")
	writeFile(t, filepath.Join(store, "p", "one.jsonl"), "a job's session")
	// Nothing below dir can go while dir is read-only.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	home.file(".kimi/sessions/old.jsonl", "the user's session")
	if got, err := Ensure("kimi", links); err == nil || got != "" || !strings.Contains(err.Error(), store) {
		t.Errorf("Ensure = %s, %v; want a failure naming %s", got, err, store)
	}
}

// TestEnsureConcurrent: jobs starting at once all succeed and leave the
// same links, whether they find them right, stale, a stale link whose
// target is absent, or a directory whose target has appeared; no
// temporary name outlives them.
func TestEnsureConcurrent(t *testing.T) {
	ownCache(t)
	home := newUserHome(t)
	signin := home.file(".claude/.credentials.json", "sign-in")
	sessions := home.dir(".claude/projects")
	history := home.path(".claude/history.jsonl")
	elsewhere := home.file(".claude/moved.json", "moved")
	links := Links{".credentials.json": signin, "projects": sessions, "history.jsonl": history}
	dir := mustEnsure(t, "claude", links)
	signinLink := filepath.Join(dir, ".credentials.json")
	projectsLink := filepath.Join(dir, "projects")
	historyLink := filepath.Join(dir, "history.jsonl")

	for _, c := range []struct {
		name            string
		historyAppeared bool
		plant           func(t *testing.T)
	}{
		{name: "links as they should be", plant: func(*testing.T) {}},
		{name: "stale links", plant: func(t *testing.T) {
			replaceLink(t, signinLink, elsewhere)
			replaceLink(t, projectsLink, elsewhere)
		}},
		{name: "a stale link whose target is absent", plant: func(t *testing.T) {
			replaceLink(t, historyLink, elsewhere)
		}},
		{name: "a directory in the place of a link, its target appeared", historyAppeared: true, plant: func(t *testing.T) {
			// The link an earlier round left gives way to the directory again.
			if err := os.Remove(historyLink); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(historyLink, "p", "one.jsonl"), "a job's session")
			home.file(".claude/history.jsonl", "the user's history")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Every round the calls at once meet each other differently.
			for range 10 {
				c.plant(t)
				const callers = 16
				type outcome struct {
					dir string
					err error
				}
				start := make(chan struct{})
				outcomes := make(chan outcome, callers)
				var wg sync.WaitGroup
				for range callers {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						dir, err := Ensure("claude", links)
						outcomes <- outcome{dir, err}
					}()
				}
				close(start)
				done := make(chan struct{})
				go func() {
					wg.Wait()
					close(done)
				}()
				select {
				case <-done:
				case <-time.After(2 * time.Minute):
					t.Fatal("the calls at once did not return within two minutes")
				}
				close(outcomes)
				for o := range outcomes {
					if o.err != nil || o.dir != dir {
						t.Errorf("a call returned %s, %v; want %s and no error", o.dir, o.err, dir)
					}
				}
				// The same result.
				assertLink(t, signinLink, signin)
				assertLink(t, projectsLink, sessions)
				if c.historyAppeared {
					assertLink(t, historyLink, history)
				} else {
					assertAbsent(t, historyLink)
				}
				// No temporary name outlives the calls.
				for _, name := range readDirNames(t, dir) {
					if strings.HasPrefix(name, linkTempPrefix) {
						t.Errorf("the temporary name %s outlived the calls", name)
					}
				}
			}
		})
	}
}
