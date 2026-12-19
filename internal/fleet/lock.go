//go:build darwin || linux

package fleet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const lockPollInterval = 50 * time.Millisecond

// errLocked is returned by lockFile in non-blocking mode when another process
// holds the lock.
var errLocked = errors.New("another freshen fleet process holds the lock")

// lockFile takes an exclusive advisory flock on path (created if missing) and
// returns the function that releases it. With block=false it fails fast with
// errLocked instead of waiting. The lock is released automatically if the
// process dies, so a crashed run never wedges the scheduled refresh.
func lockFile(path string, block bool) (func(), error) {
	return lockFileContext(opCtx, path, block)
}

func lockFileContext(ctx context.Context, path string, block bool) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	// Always take the lock non-blocking and poll when asked to wait, so a wait
	// ends at opCtx's deadline instead of hanging in the kernel forever.
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, err
		}
		if !block {
			_ = f.Close()
			return nil, errLocked
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, fmt.Errorf("waiting for lock %s: %w", path, ctx.Err())
		case <-time.After(lockPollInterval):
		}
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// fleetLockPath serialises fleety runs that create or remove runners, so the
// scheduled refresh and an interactive run never mint or recreate the same
// runner at once.
func fleetLockPath() string {
	return filepath.Join(configDir(), "fleet.lock")
}

// A reconcile owns this lease. Drain temporarily releases it, then restores it
// before returning to inventory/provisioning. release is safe after a failed
// reacquisition and when used by both a drain and its outer defer.
type fleetLease struct{ unlock func() }

func (l *fleetLease) acquire() error {
	if l.unlock != nil {
		return nil
	}
	unlock, err := lockFile(fleetLockPath(), true)
	if err == nil {
		l.unlock = unlock
	}
	return err
}

func (l *fleetLease) release() {
	if l.unlock != nil {
		l.unlock()
		l.unlock = nil
	}
}
