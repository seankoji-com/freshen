//go:build darwin || linux

package fleet

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Each `freshen fleet refresh` pass records what it saw of the Docker pool, so a
// refresh agent that exits 0 is not mistaken for a pool with capacity. The
// installed agent once ran hourly instead of every minute and reported exit 0
// for 168 runs while all eight runners sat stopped; `freshen fleet status` reads this
// file to show how old the last pass is and how many runners it left running.

// refreshStaleAfter is how old the last pass may be before `freshen fleet status`
// calls it stale: three backstop intervals (REFRESH_INTERVAL in the Makefile is
// 60s), the same margin the supervisor heartbeat gets.
const refreshStaleAfter = 3 * time.Minute

// refreshSnapshot is one pass's inventory. It holds counts and runner letters
// only: no tokens, JIT configs or error text.
type refreshSnapshot struct {
	// At is when the pass inspected the pool (under fleet.lock), or when it
	// ended if it never got that far.
	At time.Time `json:"at"`
	// OK is the pass's exit status; it does not say the pool has capacity.
	OK bool `json:"ok"`
	// Desired is LINUX_COUNT (clamped to MAX_COUNT_TOTAL) as the pass read it.
	Desired int `json:"desired"`
	// Observed is false when the pass could not inspect every desired
	// runner, so Running says nothing.
	Observed bool `json:"observed"`
	// Running counts the desired runners found running once the pass was
	// done: kept, replaced, or held in supervisor backoff.
	Running int `json:"running"`
	// Replaced are the exited or missing runners recreated and confirmed up;
	// Failed are those recreated that did not stay up.
	Replaced []string `json:"replaced,omitempty"`
	Failed   []string `json:"failed,omitempty"`
	Blocked  []string `json:"blocked_busy,omitempty"`
}

func refreshSnapshotPath() string {
	return filepath.Join(configDir(), "refresh.inventory")
}

func refreshPendingPath() string { return refreshSnapshotPath() + ".pending" }

// beginRefreshSnapshot and writeRefreshSnapshot run under fleet.lock. The
// marker survives a crash or failed publication so status cannot trust an old
// healthy snapshot. No pass can publish after releasing the fleet lock.
func beginRefreshSnapshot() error {
	if err := writeFileAtomic(refreshPendingPath(), []byte("pending\n"), 0o600); err != nil {
		return err
	}
	// Invalidate the preceding observation before inspecting the pool. If
	// later publication fails, loss of the marker alone cannot reveal the old
	// healthy snapshot. An invalidation failure stops the pass before work.
	data, err := json.Marshal(refreshSnapshot{At: time.Now()})
	if err != nil {
		return err
	}
	return writeFileAtomic(refreshSnapshotPath(), append(data, '\n'), 0o600)
}

func writeRefreshSnapshot(s refreshSnapshot) error {
	data, err := json.Marshal(s)
	if err == nil {
		err = writeFileAtomic(refreshSnapshotPath(), append(data, '\n'), 0o600)
	}
	if err == nil {
		err = os.Remove(refreshPendingPath())
	}
	return err
}

func readRefreshSnapshot() (refreshSnapshot, error) {
	var s refreshSnapshot
	data, err := os.ReadFile(refreshSnapshotPath())
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return s, err
	}
	for _, key := range []string{"at", "ok", "desired", "observed", "running"} {
		value, present := fields[key]
		if !present || string(value) == "null" {
			return s, fmt.Errorf("missing or null %s", key)
		}
	}
	if s.At.IsZero() {
		return s, errors.New("no timestamp")
	}
	if s.Desired < 0 || s.Desired > len(Letters) || s.Running < 0 || s.Running > s.Desired {
		return s, errors.New("invalid runner counts")
	}
	return s, nil
}

// refreshFreshness describes the last refresh pass for `freshen fleet status`. ok is
// false when there is no recent pass, the pass failed, or it left fewer
// runners running than desired.
func refreshFreshness(now time.Time) (desc string, ok bool) {
	unlock, lockErr := lockFile(fleetLockPath(), false)
	if lockErr != nil {
		return "unknown (fleet operation in progress or lock unavailable)", false
	}
	defer unlock()
	if _, err := os.Lstat(refreshPendingPath()); err == nil || !errors.Is(err, os.ErrNotExist) {
		return "unknown (refresh inventory publication incomplete)", false
	}
	s, lockErr := readRefreshSnapshot()
	if errors.Is(lockErr, os.ErrNotExist) {
		return "missing (no refresh has recorded inventory: is the refresh agent installed and running?)", false
	}
	if lockErr != nil {
		return fmt.Sprintf("unreadable (%s: %v)", refreshSnapshotPath(), lockErr), false
	}
	age := max(now.Sub(s.At), 0).Round(time.Second)
	var b strings.Builder
	fmt.Fprintf(&b, "%s ago", age)
	ok = true
	if age > refreshStaleAfter {
		fmt.Fprintf(&b, ", STALE (older than %s: check the installed refresh agent's interval)", refreshStaleAfter)
		ok = false
	}
	if !s.OK {
		b.WriteString(", FAILED")
		ok = false
	}
	switch {
	case !s.Observed:
		fmt.Fprintf(&b, ": %d desired, running unknown (runners not all inspected)", s.Desired)
		ok = ok && s.Desired == 0
	case s.Running < s.Desired:
		fmt.Fprintf(&b, ": %d/%d running, BELOW DESIRED", s.Running, s.Desired)
		ok = false
	default:
		fmt.Fprintf(&b, ": %d/%d running", s.Running, s.Desired)
	}
	if len(s.Replaced) > 0 {
		b.WriteString(", replaced " + strings.Join(s.Replaced, ","))
	}
	if len(s.Failed) > 0 {
		b.WriteString(", failed to start " + strings.Join(s.Failed, ","))
	}
	if len(s.Blocked) > 0 {
		b.WriteString(", reconcile blocked by busy registrations " + strings.Join(s.Blocked, ","))
	}
	return b.String(), ok
}
