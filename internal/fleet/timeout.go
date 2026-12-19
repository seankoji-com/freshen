//go:build darwin || linux

package fleet

import (
	"context"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Bounds on everything fleety waits for. The supervisor and the scheduled
// refresh replace runners holding fleet.lock; without them one stalled
// connection (sleep/wake, VPN flip, hung daemon) wedges the process, every
// later run waits or exits errLocked, and the JIT runner pool silently drains.
const (
	// httpTimeout caps one GitHub API / OAuth request, body included.
	httpTimeout = 30 * time.Second
	// queryTimeout caps the quick docker/launchctl calls (ps, inspect, info, rm).
	queryTimeout = 30 * time.Second
	// composeTimeout caps docker compose stop/rm/up, which may pull an image.
	composeTimeout = 5 * time.Minute
	// cmdWaitDelay bounds how long Wait lingers on a killed command's output
	// pipes if a descendant escaped the process group.
	cmdWaitDelay = 2 * time.Second
)

// refreshDeadline caps a whole `freshen fleet refresh`, lock wait included. A variable
// so tests can shorten it.
var refreshDeadline = 10 * time.Minute

// httpClient is the one client for every outbound HTTP call; http.DefaultClient
// has no timeout. A variable so tests can shorten it.
var httpClient = &http.Client{Timeout: httpTimeout}

// opCtx bounds every outbound call of the current run: HTTP requests, child
// processes and blocking lock waits. cmdRefresh swaps in a context with
// refreshDeadline; interactive commands keep Background and rely on the
// per-call timeouts. Package-level like githubAPIBase, so tests using it must
// not run in parallel.
var opCtx = context.Background()

// runTimed runs name under opCtx, capped at timeout, and returns stdout (or
// stdout+stderr when combined). A command killed by either bound returns an
// error wrapping context.DeadlineExceeded that names what timed out.
func runTimed(timeout time.Duration, dir string, combined bool, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(opCtx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.WaitDelay = cmdWaitDelay
	// Kill the whole process group: docker compose, gum spin and shells run
	// children that would otherwise outlive the timeout, keep mutating the pool
	// after fleet.lock is released, and overlap the next refresh.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	var out []byte
	var err error
	if combined {
		out, err = cmd.CombinedOutput()
	} else {
		out, err = cmd.Output()
	}
	if err != nil && ctx.Err() != nil {
		err = timeoutError(ctx, timeout, name, args)
	}
	return out, err
}

// timeoutError explains which bound ended a command: its own timeout or the
// run-wide deadline.
func timeoutError(ctx context.Context, timeout time.Duration, name string, args []string) error {
	desc := strings.TrimSpace(name + " " + strings.Join(args[:min(len(args), 2)], " "))
	if opCtx.Err() != nil {
		return fmt.Errorf("%s aborted: run deadline exceeded: %w", desc, context.DeadlineExceeded)
	}
	return fmt.Errorf("%s timed out after %s: %w", desc, timeout, ctx.Err())
}
