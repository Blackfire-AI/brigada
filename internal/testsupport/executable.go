package testsupport

import (
	"os"
	"syscall"
)

// WriteExecutable writes data to path with the executable bit, holding
// the fork lock across the open, the write and the close: a child
// forked while the write descriptor is open inherits it, and its own
// exec of the file then fails with ETXTBSY ("text file busy"). The
// lock is what stops that fork, which takes it for writing.
func WriteExecutable(path string, data []byte) error {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
