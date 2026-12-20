// Package oplock keeps moonbit's scans and cleans from overlapping across
// processes. The daemon, the timer services, the TUI and the desktop panel's
// sudo helper are separate programs that read and write the same root
// session cache, so an in-process semaphore alone cannot serialize them.
package oplock

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/Nomadcxx/moonbit/internal/paths"
	"golang.org/x/sys/unix"
)

// Path is the lock file. /run/moonbit is the daemon's runtime directory; the
// lock is created there by whichever moonbit runs first.
const systemLock = "/run/moonbit/op.lock"

var Path = systemLock

// ErrBusy reports that another moonbit process holds the lock. Its text is
// the daemon's long-standing busy message, which panels already recognise.
var ErrBusy = errors.New("another operation in progress")

// TryAcquire takes the lock without waiting. Ordinary users cannot
// create files under /run, so serialize their local work in their cache.
func TryAcquire() (func(), error) {
	path := Path
	perm := os.FileMode(0755)
	if path == systemLock && os.Geteuid() != 0 {
		cache, err := paths.CacheFile()
		if err != nil {
			return nil, err
		}
		path = filepath.Join(filepath.Dir(cache), "op.lock")
		perm = 0700
	}
	if err := paths.MkdirAll(filepath.Dir(path), perm); err != nil {
		return nil, err
	}
	// 0600: flock(2) does not need a writable fd, so a world-readable lock
	// can be pinned LOCK_EX by any local user. The directory stays 0755 so
	// the panel socket under /run/moonbit remains connectable.
	f, err := paths.OpenFile(path, os.O_CREATE|os.O_RDWR|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, nil
}
