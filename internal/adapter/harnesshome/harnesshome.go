// Package harnesshome makes the directory a repository job's CLI takes
// as its configuration directory. That directory may hold the links
// Ensure makes (the sign-in and the session store a CLI keeps beside
// its configuration), what brigada's adapters write there before the
// CLI runs, and what a job's CLI writes there afterwards. Everything
// else of the user's configuration stays out of reach of a repository
// job, which otherwise loads the user's personal plugins, hooks and
// settings.
package harnesshome

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// harnessName is the shape a harness name must have: it ends the path
// of the harness's directory.
var harnessName = regexp.MustCompile(`^[a-z0-9-]+$`)

// linkTempPrefix starts the name under which Ensure makes a link before
// it renames the link into place.
const linkTempPrefix = ".brigada-link-"

// Links maps a name under the directory to an absolute path in the
// user's own directories, which the job's CLI reaches through the link:
// a sign-in file, a session store.
type Links map[string]string

// Ensure returns dir, the directory a job's CLI of harness takes as its
// configuration directory: <user cache dir>/brigada/harness-home/<harness>,
// a directory that is not a symbolic link, made with mode 0700 at every
// level brigada creates. It settles each pair of links under dir.
//
// While a pair's target exists (a file or a directory, links followed),
// dir/<name> is a symbolic link to it; a link pointing elsewhere is
// replaced, and each link is made under a temporary name and renamed
// into place, so two jobs starting at once both succeed and leave the
// same result. When the target does not exist, a link left at that name
// is removed.
//
// Ensure copies nothing, and writes or creates nothing outside dir:
// never in a target, never under the user's home or user directories
// (dir itself is under the user cache dir, which on Linux is under the
// home). Into dir it puts nothing beyond the links links names and the
// temporary names it renames into place; what it finds there under
// another name it leaves alone. The one exception is at a name links
// names: a file or a directory a job's CLI made there while the target
// was absent is removed, with its contents, for the link once the
// target exists, since nothing in it is the user's. While the target is
// absent that file or directory is left alone, for a job's CLI may be
// using it, and no link is made. An error names the path.
func Ensure(harness string, links Links) (dir string, err error) {
	if !harnessName.MatchString(harness) {
		return "", fmt.Errorf("%q is not a harness name ([a-z0-9-]+)", harness)
	}
	names := slices.Sorted(maps.Keys(links))
	for _, name := range names {
		switch target := links[name]; {
		case !oneName(name):
			return "", fmt.Errorf("the link name %q is not one name under the directory", name)
		case !filepath.IsAbs(target):
			return "", fmt.Errorf("the target of the link %s is not an absolute path: %s", name, target)
		}
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("the user cache directory: %w", err)
	}
	dir = filepath.Join(cache, "brigada", "harness-home", harness)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("make the directory %s: %w", dir, err)
	}
	// MkdirAll accepts a link to a directory; the harness home must be
	// the directory itself.
	if info, err := os.Lstat(dir); err != nil {
		return "", fmt.Errorf("read the directory %s: %w", dir, err)
	} else if info.Mode()&fs.ModeSymlink != 0 {
		return "", fmt.Errorf("%s is a symbolic link, not the directory of a harness home", dir)
	} else if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	for _, name := range names {
		if err := ensureLink(filepath.Join(dir, name), links[name]); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// oneName reports whether name is one element under the directory:
// neither empty nor a path.
func oneName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}

// ensureLink makes path, under dir, a link to target while the target
// exists, and removes the link left at path once it does not.
func ensureLink(path, target string) error {
	if _, err := os.Stat(target); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("read %s, the target of the link %s: %w", target, path, err)
		}
		return removeLink(path)
	}
	if link, err := os.Readlink(path); err == nil && link == target {
		return nil
	}
	if info, err := os.Lstat(path); err == nil && info.IsDir() {
		// A directory a job's CLI made there while the target was absent.
		// Nothing in it is the user's, and a rename cannot replace it.
		if err := os.RemoveAll(path); err != nil {
			// Another Ensure at the same time may have removed the
			// directory and renamed its link into place, or unlinked
			// that link to rename its own. Where no directory is left,
			// nothing that is there failed to go, and the link made
			// below takes the name; a directory still there, or one
			// Lstat cannot tell of, is the failure.
			switch left, statErr := os.Lstat(path); {
			case statErr == nil && left.IsDir(), statErr != nil && !errors.Is(statErr, fs.ErrNotExist):
				return fmt.Errorf("remove %s, the directory in the place of the link to %s: %w", path, target, err)
			}
		}
	}
	tmp, err := makeLink(filepath.Dir(path), target)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("move the link %s to %s: %w", tmp, path, err)
	}
	return nil
}

// removeLink removes the link at path, whose target is gone. Whatever
// else is there stays: a job's CLI may be using it.
func removeLink(path string) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("read %s: %w", path, err)
	case info.Mode()&fs.ModeSymlink == 0:
		return nil
	}
	// Another Ensure may have removed the link meanwhile.
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the link %s: %w", path, err)
	}
	return nil
}

// makeLink makes a link to target under dir, at a name of its own for
// the caller to rename into place: two Ensure calls at once never share
// a name.
func makeLink(dir, target string) (path string, err error) {
	var b [8]byte
	for range 10 {
		if _, err := rand.Read(b[:]); err != nil {
			return "", fmt.Errorf("name a link to %s under %s: %w", target, dir, err)
		}
		path = filepath.Join(dir, linkTempPrefix+hex.EncodeToString(b[:]))
		err = os.Symlink(target, path)
		switch {
		case errors.Is(err, fs.ErrExist):
			continue
		case err != nil:
			return "", fmt.Errorf("make the link %s: %w", path, err)
		}
		return path, nil
	}
	return "", fmt.Errorf("no free name for a link to %s under %s", target, dir)
}
