//go:build darwin || linux

package fleet

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Keep all audit output off the developer's real Library/Logs, including tests
// that exercise low-level helpers without setting up a temporary config.
func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "fleety-audit-tests-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	auditDirectory = dir
	if err := os.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config")); err != nil {
		return 1
	}
	if err := os.Setenv("HOME", filepath.Join(dir, "home")); err != nil {
		return 1
	}
	// Test fixtures must never fall through to production GitHub/OAuth APIs.
	httpClient = &http.Client{Timeout: httpTimeout, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Hostname() {
		case "localhost", "127.0.0.1", "::1":
			return http.DefaultTransport.RoundTrip(r)
		default:
			return nil, fmt.Errorf("test blocked non-local HTTP request")
		}
	})}
	return m.Run()
}

func TestAuditFieldsAndSecretExclusion(t *testing.T) {
	old := auditDirectory
	auditDirectory = t.TempDir()
	t.Cleanup(func() { auditDirectory = old })
	c := defaultConfig()
	c.LinuxCount, c.MacCount, c.force, c.token = 2, 1, true, "TOKEN-MUST-NOT-APPEAR"
	finish, auditErr := c.beginAudit("teardown-linux", []string{"mbp-alpha"})
	if auditErr != nil {
		t.Fatal(auditErr)
	}
	auditErr = fmt.Errorf("secret command output: %s", c.token)
	finish(&auditErr)
	data, readErr := os.ReadFile(auditPath())
	if readErr != nil {
		t.Fatal(readErr)
	}
	if strings.Contains(string(data), c.token) || strings.Contains(string(data), "secret command") {
		t.Fatal("audit exposed command/error data")
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("audit lines = %d, want intent and outcome", len(lines))
	}
	for i, line := range lines {
		var r auditRecord
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		if r.PID != os.Getpid() || r.ParentPID != os.Getppid() || r.User == "" || r.Timestamp.IsZero() ||
			r.RequestedCounts.Linux != 2 || r.RequestedCounts.MacOS != 1 || !r.Force ||
			len(r.Runners) != 1 || r.Runners[0] != "mbp-alpha" || r.Outcome != []string{"started", "failed"}[i] {
			t.Fatalf("incorrect audit record: %+v", r)
		}
	}
	st, auditErr := os.Stat(auditPath())
	if auditErr != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("audit permissions: %v %v", st, auditErr)
	}
}

func TestAuditRotationIsBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleety-audit.log")
	r := auditRecord{Action: "scale", Outcome: "succeeded"}
	data, marshalErr := json.Marshal(r)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	limit := int64(len(data) + 1)
	for range 10 {
		if err := appendAudit(path, r, limit); err != nil {
			t.Fatal(err)
		}
	}
	files, marshalErr := filepath.Glob(path + ".*")
	if marshalErr != nil || len(files) != auditBackups+1 { // three backups and lock
		t.Fatalf("unbounded rotation: %v %v", files, marshalErr)
	}
	for _, file := range append(files, path) {
		st, err := os.Stat(file)
		if err != nil || st.Size() > limit {
			t.Fatalf("oversized audit file: %v %v", st, err)
		}
	}
}
