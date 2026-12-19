//go:build darwin || linux

package fleet

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func shortDrainPoll(t *testing.T) {
	t.Helper()
	old := drainPollInterval
	drainPollInterval = time.Millisecond
	t.Cleanup(func() { drainPollInterval = old })
}

func TestDrainStopsIdleBeforeWaitingAndBusyAfterJob(t *testing.T) {
	shortDrainPoll(t)
	c := defaultConfig()
	c.Org, c.drainTimeout = "fixture", time.Second
	var stopped [][]string
	lists := 0
	round5HTTP(t, func(r *http.Request) (int, string) {
		if r.Method != http.MethodGet {
			t.Fatalf("unexpected mutation: %s", r.Method)
		}
		lists++
		if lists <= 2 { // initial lookup plus the under-lock pre-stop check
			return 200, `{"total_count":2,"runners":[{"id":1,"name":"mbp-alpha","busy":true},{"id":2,"name":"mbp-beta","busy":false}]}`
		}
		if !reflect.DeepEqual(stopped, [][]string{{"beta"}}) {
			t.Fatalf("idle runner was not stopped before polling busy runner: %v", stopped)
		}
		return 200, `{"total_count":1,"runners":[{"id":1,"name":"mbp-alpha","busy":false}]}`
	})
	err := c.drain("linux", []string{"alpha", "beta"}, "SECRET", func(letters []string, _ string) error {
		stopped = append(stopped, letters)
		return nil
	})
	if err != nil || !reflect.DeepEqual(stopped, [][]string{{"beta"}, {"alpha"}}) {
		t.Fatalf("drain: %v, stopped %v", err, stopped)
	}
}

func TestDrainTimeoutAndCancellationLeaveBusyRunner(t *testing.T) {
	for _, mode := range []string{"linux", "macos"} {
		for _, cancelRun := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cancel=%v", mode, cancelRun), func(t *testing.T) {
				shortDrainPoll(t)
				c := defaultConfig()
				c.drainTimeout = 10 * time.Millisecond
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				old := opCtx
				opCtx = ctx
				t.Cleanup(func() { opCtx = old })
				round5HTTP(t, func(*http.Request) (int, string) {
					if cancelRun {
						cancel()
					}
					return 200, fmt.Sprintf(`{"total_count":1,"runners":[{"id":1,"name":%q,"busy":true}]}`, c.runnerName(mode, "alpha"))
				})
				err := c.drain(mode, []string{"alpha"}, "fixture", func([]string, string) error {
					t.Fatal("busy runner was interrupted")
					return nil
				})
				want := error(context.DeadlineExceeded)
				if cancelRun {
					want = context.Canceled
				}
				if !errors.Is(err, want) || !strings.Contains(err.Error(), c.runnerName(mode, "alpha")) {
					t.Fatalf("missing bounded drain failure: %v", err)
				}
			})
		}
	}
}

func TestDrainUnknownStateNeverStopsAndForceIsExplicit(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%v", force), func(t *testing.T) {
			c := defaultConfig()
			c.force = force
			queries, stops := 0, 0
			round5HTTP(t, func(*http.Request) (int, string) {
				queries++
				return 503, `{"message":"unavailable"}`
			})
			err := c.drain("linux", []string{"alpha"}, "fixture", func([]string, string) error {
				stops++
				return nil
			})
			if force && (err != nil || stops != 1 || queries != 0) {
				t.Fatalf("explicit force did not bypass wait: %v, %d stops, %d queries", err, stops, queries)
			}
			if !force && (err == nil || stops != 0 || queries != 1) {
				t.Fatalf("unknown busy state allowed stop: %v, %d stops, %d queries", err, stops, queries)
			}
		})
	}
}

func TestDrainRejectsMalformedInventoryBeforeEitherStopCheck(t *testing.T) {
	for _, body := range []string{`null`, `{}`, `{"runners":null}`, `{"runners":[]}`, `{"total_count":null,"runners":[]}`, `{"total_count":1,"runners":[{"id":1,"busy":true}]}`, `{"total_count":1,"runners":[]}`, `{"total_count":2,"runners":[{"id":2,"name":"other","busy":false}]}`} {
		for _, atCheck := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/check=%d", body, atCheck), func(t *testing.T) {
				c := defaultConfig()
				queries, stops := 0, 0
				round5HTTP(t, func(*http.Request) (int, string) {
					queries++
					if queries == atCheck {
						return 200, body
					}
					return 200, `{"total_count":1,"runners":[{"id":1,"name":"mbp-alpha","busy":false}]}`
				})
				err := c.drain("linux", []string{"alpha"}, "fixture", func([]string, string) error { stops++; return nil })
				if err == nil || stops != 0 || queries != atCheck {
					t.Fatalf("malformed inventory allowed stop: err=%v stops=%d queries=%d", err, stops, queries)
				}
			})
		}
	}
}

func TestTeardownBusyDoesNotMutateDockerOrRunNativeService(t *testing.T) {
	shortDrainPoll(t)
	useTempConfig(t)
	c := defaultConfig()
	c.Org, c.RunnerBase, c.drainTimeout = "fixture", t.TempDir(), 10*time.Millisecond
	dir := filepath.Join(c.RunnerBase, "mac-alpha")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	capture := filepath.Join(t.TempDir(), "calls")
	t.Setenv("DOCKER_ARGS", capture)
	stubDocker(t, `[ "$1" = ps ] && exit 0
printf '%s\n' "$*" >> "$DOCKER_ARGS"; exit 99`)
	for _, tool := range []string{"svc.sh", "config.sh"} {
		if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\necho unexpected >> \"$DOCKER_ARGS\"\nexit 99\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	round5HTTP(t, func(*http.Request) (int, string) {
		return 200, `{"total_count":2,"runners":[{"id":1,"name":"mbp-alpha","busy":true},{"id":2,"name":"mac-alpha","busy":true}]}`
	})
	if err := c.teardownLinux([]string{"alpha"}, "fixture"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Linux busy teardown: %v", err)
	}
	if err := c.teardownMacOS([]string{"alpha"}, "fixture"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("macOS busy teardown: %v", err)
	}
	if data, err := os.ReadFile(capture); !os.IsNotExist(err) {
		t.Fatalf("busy teardown operated fleet: %s %v", data, err)
	}
}

func TestDrainFlagsRejectInvalidTimeouts(t *testing.T) {
	for _, args := range [][]string{{"--drain-timeout"}, {"--drain-timeout=0"}, {"--drain-timeout=-1s"}, {"--drain-timeout=25h"}, {"--drain-timeout=garbage"}} {
		if err := run(args); err == nil || !strings.Contains(err.Error(), "--drain-timeout") {
			t.Fatalf("invalid timeout accepted: %v: %v", args, err)
		}
	}
}

func TestCountCLIHonoursDrainFlagsAndPersistsLowerCounts(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%v", force), func(t *testing.T) {
			shortDrainPoll(t)
			useTempConfig(t)
			t.Setenv("HOME", t.TempDir())
			old := auditDirectory
			auditDirectory = t.TempDir()
			t.Cleanup(func() { auditDirectory = old })
			c := defaultConfig()
			c.Org, c.ClientID, c.LinuxCount = "fixture", "fixture-client", 1
			if err := c.save(); err != nil {
				t.Fatal(err)
			}
			if err := saveOAuth(oauthPath(), freshSession(time.Now())); err != nil {
				t.Fatal(err)
			}
			capture := filepath.Join(t.TempDir(), "calls")
			t.Setenv("DOCKER_ARGS", capture)
			stubDocker(t, `printf '%s\n' "$*" >> "$DOCKER_ARGS"; exit 0`)
			round5HTTP(t, func(*http.Request) (int, string) {
				return 200, `{"total_count":1,"runners":[{"id":1,"name":"mbp-alpha","busy":true}]}`
			})
			args := []string{"--drain-timeout", "500ms", "0", "0"}
			if force {
				args = []string{"0", "0", "--force", "--drain-timeout=500ms"}
			}
			err := run(args)
			if force && err != nil || !force && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("CLI drain result for %v: %v", args, err)
			}
			saved, err := load()
			if err != nil || saved.LinuxCount != 0 || saved.MacCount != 0 || saved.force || saved.drainTimeout != 0 {
				t.Fatalf("lower counts or invocation-only flags persisted incorrectly: %+v %v", saved, err)
			}
			data, err := os.ReadFile(capture)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(string(data), "\n") {
				if !force && strings.Contains(line, "alpha") && !strings.HasPrefix(line, "inspect ") {
					t.Fatalf("CLI interrupted busy alpha without --force: %s", line)
				}
			}
			if force && !strings.Contains(string(data), "rm -f github-runner-mbp-alpha") {
				t.Fatalf("--force did not reach removal: %s", data)
			}
			audit, err := os.ReadFile(auditPath())
			if err != nil || !strings.Contains(string(audit), fmt.Sprintf(`"force":%t`, force)) || !strings.Contains(string(audit), `"action":"scale"`) {
				t.Fatalf("CLI request/override not audited: %s %v", audit, err)
			}
		})
	}
}

func TestAuditFailurePreventsScaleAndStop(t *testing.T) {
	old := auditDirectory
	auditDirectory = filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(auditDirectory, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { auditDirectory = old })
	useTempConfig(t)
	c := defaultConfig()
	c.force = true
	stubDocker(t, "exit 99")
	if err := applyCounts(c, 0, 0); err == nil || !strings.Contains(err.Error(), "audit") {
		t.Fatalf("scale proceeded without audit: %v", err)
	}
	if fileExists(configPath()) {
		t.Fatal("counts changed before audit succeeded")
	}
	if err := c.teardownLinux([]string{"alpha"}, "fixture"); err == nil || !strings.Contains(err.Error(), "audit") {
		t.Fatalf("stop proceeded without audit: %v", err)
	}
}
