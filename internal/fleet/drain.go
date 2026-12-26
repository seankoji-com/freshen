//go:build darwin || linux

package fleet

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

const defaultDrainTimeout = 30 * time.Minute
const maxDrainTimeout = 24 * time.Hour

var drainPollInterval = 5 * time.Second

// Refresh once on 401 through the existing OAuth load/refresh/save lock. The
// 24-hour window forces refresh even when the saved expiry still looks valid.
// Never start an interactive device flow during drain.
func (c *Config) drainRunners(token *string) ([]ghRunner, error) {
	runners, err := c.orgRunners(*token)
	var ae *apiError
	if !errors.As(err, &ae) || ae.Status != http.StatusUnauthorized {
		return runners, err
	}
	tok, needFlow, err := c.loadOrRefreshLocked(maxDrainTimeout)
	if err != nil {
		return nil, err
	}
	if needFlow || tok == nil || tok.AccessToken == "" {
		return nil, errors.New("drain needs a new OAuth session; run freshen fleet login")
	}
	c.token, *token = tok.AccessToken, tok.AccessToken
	return c.orgRunners(*token)
}

type drainNotice struct {
	set     string
	printed time.Time
	started bool
}

// Console summaries may repeat once a minute. Audit writes happen only when
// the busy set changes, independently of polling or console summaries.
func (n *drainNotice) update(c *Config, names []string, deadline, now time.Time) error {
	names = slices.Sorted(slices.Values(names))
	set := strings.Join(names, ", ")
	changed := !n.started || set != n.set
	if changed && (len(names) > 0 || n.started) {
		if err := c.audit("drain-wait", names, "state_changed"); err != nil {
			return err
		}
	}
	if len(names) > 0 && (changed || now.Sub(n.printed) >= time.Minute) {
		infoLine(fmt.Sprintf("waiting for busy runners: %s; %s remaining (use --force to interrupt jobs)", set, max(deadline.Sub(now), 0).Round(time.Second)))
		n.printed = now
	} else if changed && n.started && len(names) == 0 {
		infoLine("busy runners finished; completing drain")
	}
	n.set, n.started = set, true
	return nil
}

// Poll and wait without fleet.lock. Each mutation takes the lock again, checks
// that the persisted target has not changed, and rechecks busy state. Refresh
// and supervise can replace surviving slots; their under-lock config reload
// excludes slots above the lowered counts, including draining ones.
func (c *Config) drain(mode string, letters []string, token string, stop func([]string, string) error) (err error) {
	if len(letters) == 0 {
		return nil
	}
	timeout := c.drainTimeout
	if timeout == 0 {
		timeout = defaultDrainTimeout
	}
	if timeout < 0 || timeout > maxDrainTimeout {
		return fmt.Errorf("drain timeout must be positive and at most %s", maxDrainTimeout)
	}
	lease := c.fleetLease
	shared := lease != nil
	if !shared {
		lease = &fleetLease{}
	}
	lease.release()
	parent := opCtx
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	opCtx = ctx
	pending := letters
	defer func() {
		lease.release()
		opCtx = parent
		outcome := "succeeded"
		if err != nil {
			outcome = "failed"
		}
		auditCtx, auditCancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = errors.Join(err, c.auditContext(auditCtx, "drain-end", c.runnerNames(mode, pending), outcome))
		auditCancel()
		if shared {
			err = errors.Join(err, lease.acquire())
		}
	}()
	if c.token != "" {
		token = c.token
	}
	var notice drainNotice
	deadline, _ := ctx.Deadline()
	for len(pending) > 0 {
		var idle, waiting []string
		if c.force {
			idle = pending
		} else {
			runners, err := c.drainRunners(&token)
			if err != nil {
				return fmt.Errorf("cannot establish busy state; leaving remaining runners untouched: %w", err)
			}
			idle, waiting = c.splitBusy(mode, pending, runners)
			if err := notice.update(c, c.runnerNames(mode, waiting), deadline, time.Now()); err != nil {
				return err
			}
		}
		if len(idle) > 0 {
			if err := lease.acquire(); err != nil {
				return err
			}
			if err := c.checkScaleRequest(); err != nil {
				return err
			}
			if !c.force {
				// A job may have arrived while waiting for the mutation lock.
				runners, err := c.drainRunners(&token)
				if err != nil {
					return err
				}
				var newlyBusy []string
				idle, newlyBusy = c.splitBusy(mode, idle, runners)
				waiting = append(waiting, newlyBusy...)
			} else {
				infoLine("FORCE: interrupting runners without waiting for jobs: " + strings.Join(c.runnerNames(mode, idle), ", "))
			}
			if len(idle) > 0 {
				if err := stop(idle, token); err != nil {
					return err
				}
			}
			lease.release()
		}
		if !c.force {
			if err := notice.update(c, c.runnerNames(mode, waiting), deadline, time.Now()); err != nil {
				return err
			}
		}
		pending = waiting
		if len(pending) == 0 {
			return nil
		}
		timer := time.NewTimer(drainPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("drain ended with busy runners left running: %s: %w (use --force to interrupt jobs)", strings.Join(c.runnerNames(mode, pending), ", "), ctx.Err())
		case <-timer.C:
		}
	}
	return nil
}

func (c *Config) splitBusy(mode string, letters []string, runners []ghRunner) (idle, busy []string) {
	byName := map[string]bool{}
	for _, r := range runners {
		byName[r.Name] = byName[r.Name] || r.Busy
	}
	for _, l := range letters {
		if slices.ContainsFunc(c.registeredNames(mode, l), func(n string) bool { return byName[n] }) {
			busy = append(busy, l)
		} else {
			idle = append(idle, l)
		}
	}
	return idle, busy
}
