package testsupport

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// WriteExecutable writes the file with the executable bit, truncates a
// file it replaces, and leaves something the OS will exec.
func TestWriteExecutable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tool")
	if err := WriteExecutable(path, []byte("#!/bin/sh\nexit 0\n")); err != nil {
		t.Fatalf("WriteExecutable: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v, want 0755", info.Mode().Perm())
	}
	if out, err := exec.Command(path).CombinedOutput(); err != nil {
		t.Fatalf("run the script: %v: %s", err, out)
	}
	if err := WriteExecutable(path, []byte("#!/bin/sh\n")); err != nil {
		t.Fatalf("WriteExecutable over an existing file: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got, want := string(data), "#!/bin/sh\n"; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
}
