package lifecycle

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A shared flock another descriptor drops inside the retry window is a
// probe, not an engine: the start must succeed.
func TestAcquireLockWaitsOutAShortSharedLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "engine.lock")
	probe, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatalf("shared flock: %v", err)
	}
	released := make(chan struct{})
	go func() {
		defer close(released)
		time.Sleep(60 * time.Millisecond)
		syscall.Flock(int(probe.Fd()), syscall.LOCK_UN)
	}()

	lock, err := AcquireLock(path)
	<-released
	if err != nil {
		t.Fatalf("AcquireLock refused while only a probe held a shared lock: %v", err)
	}
	defer lock.Release()
	if pid := EnginePid(path); pid != os.Getpid() {
		t.Errorf("EnginePid = %d, want %d", pid, os.Getpid())
	}
}

// A live exclusive holder is still refused, naming its pid, and the
// refusal comes back within about a second.
func TestAcquireLockStillRefusesALiveHolderQuickly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "engine.lock")
	first, err := AcquireLock(path)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	defer first.Release()

	start := time.Now()
	second, err := AcquireLock(path)
	elapsed := time.Since(start)
	if err == nil {
		second.Release()
		t.Fatal("a second engine took the lock; want refusal")
	}
	if want := fmt.Sprintf("pid %d", os.Getpid()); !strings.Contains(err.Error(), want) {
		t.Errorf("refusal = %q, want it to name %q", err, want)
	}
	if elapsed > time.Second {
		t.Errorf("refusal took %v, want under a second", elapsed)
	}
}

func TestEnginePidIsZeroWithoutAnEngineAndTheHolderWithOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "engine.lock")
	if pid := EnginePid(path); pid != 0 {
		t.Fatalf("EnginePid with no lock file = %d, want 0", pid)
	}
	lock, err := AcquireLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if pid := EnginePid(path); pid != os.Getpid() {
		t.Errorf("EnginePid under an engine = %d, want %d", pid, os.Getpid())
	}
	lock.Release()
	if pid := EnginePid(path); pid != 0 {
		t.Errorf("EnginePid after release = %d, want 0 (file remains)", pid)
	}
}
