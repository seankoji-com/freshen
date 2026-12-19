//go:build darwin || linux

package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

const auditMaxBytes = 5 * 1024 * 1024
const auditBackups = 3

// Tests override the directory for the entire test process, including helpers
// that intentionally use a synthetic HOME. Production always uses Library/Logs.
var auditDirectory string

type auditRecord struct {
	Timestamp       time.Time `json:"timestamp"`
	PID             int       `json:"pid"`
	ParentPID       int       `json:"parent_pid"`
	User            string    `json:"user"`
	Action          string    `json:"action"`
	RequestedCounts struct {
		Linux int `json:"linux"`
		MacOS int `json:"macos"`
	} `json:"requested_counts"`
	Runners []string `json:"runners"`
	Force   bool     `json:"force"`
	Outcome string   `json:"outcome"`
}

func auditPath() string {
	dir := auditDirectory
	if dir == "" {
		dir = filepath.Join(os.Getenv("HOME"), "Library", "Logs")
	}
	return filepath.Join(dir, "fleety-audit.log")
}

// Only these typed fields reach disk. Never include argv, environment, command
// output or error strings, which can contain OAuth or JIT credentials.
func (c *Config) audit(action string, names []string, outcome string) error {
	return c.auditContext(opCtx, action, names, outcome)
}

func (c *Config) auditContext(ctx context.Context, action string, names []string, outcome string) error {
	r := auditRecord{Timestamp: time.Now().UTC(), PID: os.Getpid(), ParentPID: os.Getppid(),
		User: strconv.Itoa(os.Getuid()), Action: action, Runners: names, Force: c.force, Outcome: outcome}
	if u, err := user.LookupId(r.User); err == nil {
		r.User = u.Username
	}
	r.RequestedCounts.Linux, r.RequestedCounts.MacOS = c.LinuxCount, c.MacCount
	if r.Runners == nil {
		r.Runners = []string{}
	}
	return appendAuditContext(ctx, auditPath(), r, auditMaxBytes)
}

// Serialize append and rotation with a separate, stable lock inode. Keep three
// old files plus the active file, each at most 5 MiB. Sync before mutating the
// fleet so even a killed interactive invocation leaves its intent on disk.
func appendAudit(path string, r auditRecord, limit int64) error {
	return appendAuditContext(opCtx, path, r, limit)
}

func appendAuditContext(ctx context.Context, path string, r auditRecord, limit int64) error {
	data, marshalErr := json.Marshal(r)
	if marshalErr != nil {
		return marshalErr
	}
	data = append(data, '\n')
	if int64(len(data)) > limit {
		return errors.New("audit record exceeds size bound")
	}
	unlock, marshalErr := lockFileContext(ctx, path+".lock", true)
	if marshalErr != nil {
		return marshalErr
	}
	defer unlock()
	if st, statErr := os.Lstat(path); statErr == nil {
		if !st.Mode().IsRegular() {
			return errors.New("audit log must be a regular file")
		}
		if st.Size()+int64(len(data)) > limit {
			for i := auditBackups; i > 0; i-- {
				src := path
				if i > 1 {
					src += "." + strconv.Itoa(i-1)
				}
				if err := os.Rename(src, path+"."+strconv.Itoa(i)); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	f, marshalErr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW, 0600)
	if marshalErr != nil {
		return marshalErr
	}
	defer func() { _ = f.Close() }()
	if err := f.Chmod(0600); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	return f.Sync()
}

// beginAudit fails closed before an unauditable action. Its deferred completion
// preserves the operation error and reports any failure to persist the result.
func (c *Config) beginAudit(action string, names []string) (func(*error), error) {
	if err := c.audit(action, names, "started"); err != nil {
		return nil, fmt.Errorf("cannot persist fleet audit: %w", err)
	}
	return func(result *error) {
		outcome := "succeeded"
		if *result != nil {
			outcome = "failed"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.auditContext(ctx, action, names, outcome); err != nil {
			*result = errors.Join(*result, fmt.Errorf("cannot persist fleet audit outcome: %w", err))
		}
	}, nil
}

func (c *Config) runnerNames(mode string, letters []string) []string {
	names := make([]string, 0, len(letters))
	for _, l := range letters {
		names = append(names, c.runnerName(mode, l))
	}
	return names
}
