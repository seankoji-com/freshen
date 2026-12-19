//go:build darwin || linux

package fleet

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// useTempConfig points the per-user config dir at a throwaway temp dir so
// load/save tests never touch (or depend on) the real ~/.config. Tests that
// call this must not run in parallel.
func useTempConfig(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

func TestDefaultConfig(t *testing.T) {
	t.Setenv("HOME", "/home/tester")
	c := defaultConfig()

	if c.Org != "" || c.LinuxCount != 0 || c.MacCount != 0 ||
		c.ExtraLabels != "" || c.ClientID != "" {
		t.Errorf("non-empty identity fields in defaults: %+v", c)
	}
	if c.RunnerBase != "/home/tester/actions-runners" {
		t.Errorf("RunnerBase = %q, want $HOME/actions-runners", c.RunnerBase)
	}
	if c.CPUS != DefaultCPUS || c.MemLimit != DefaultMemLimit {
		t.Errorf("CPUS/MemLimit defaults wrong: %+v", c)
	}
	if c.MaxTotal != DefaultMaxTotal {
		t.Errorf("MaxTotal default wrong: %d", c.MaxTotal)
	}
	if c.Image != DefaultImage || !strings.HasSuffix(c.Image, "-ubuntu-noble") {
		t.Errorf("unexpected default image: %q", c.Image)
	}
}

func TestLoadUpgradesRetiredDefaultImage(t *testing.T) {
	useTempConfig(t)
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	for img, want := range map[string]string{
		"myoung34/github-runner:2.337.0-ubuntu-jammy": DefaultImage,
		"myoung34/github-runner:2.330.0-ubuntu-jammy": "myoung34/github-runner:2.330.0-ubuntu-jammy",
		"ghcr.io/example/runner:custom":               "ghcr.io/example/runner:custom",
	} {
		if err := os.WriteFile(configPath(), []byte("IMAGE="+img+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := load()
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if c.Image != want {
			t.Errorf("IMAGE=%s loaded as %q, want %q", img, c.Image, want)
		}
	}
}

func TestConfigDir(t *testing.T) {
	t.Setenv("HOME", "/home/tester")

	t.Setenv("XDG_CONFIG_HOME", "/xdg")
	if got := configDir(); got != "/xdg/zsh-macos-docker-fleety" {
		t.Errorf("configDir with XDG_CONFIG_HOME = %q", got)
	}
	if got := configPath(); got != "/xdg/zsh-macos-docker-fleety/fleety.conf" {
		t.Errorf("configPath = %q", got)
	}
	if got := composePath(); got != "/xdg/zsh-macos-docker-fleety/docker-compose.yml" {
		t.Errorf("composePath = %q", got)
	}

	t.Setenv("XDG_CONFIG_HOME", "")
	if got := configDir(); got != "/home/tester/.config/zsh-macos-docker-fleety" {
		t.Errorf("configDir without XDG_CONFIG_HOME = %q", got)
	}
}

func TestLoadMissingConfigReturnsDefaults(t *testing.T) {
	useTempConfig(t)
	t.Setenv("HOME", "/home/tester")

	c, err := load()
	if err != nil {
		t.Fatalf("load missing config: %v", err)
	}
	if c.Org != "" || c.LinuxCount != 0 || c.MaxTotal != DefaultMaxTotal {
		t.Errorf("expected defaults for missing config, got %+v", c)
	}
}

func TestLoadParsesKeys(t *testing.T) {
	useTempConfig(t)
	dir := configDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	conf := `# fleet config
ORG = "seankoji-com"
LINUX_COUNT=5
macos_count=2
EXTRA_LABELS="gpu,canary"
GITHUB_CLIENT_ID=Iv1.abc123
RUNNER_BASE=~/custom-runners
CPUS=2.0
MEM_LIMIT=4g
MAX_COUNT_TOTAL=7
MAX_COUNT_LINUX=6
MAX_COUNT_MACOS=7
IMAGE=myoung34/github-runner:1.0.0-test
PAT_OP_REF=op://vault/item/field
BOGUS_KEY=ignored
`
	if err := os.WriteFile(configPath(), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	want := defaultConfig()
	want.Org = "seankoji-com"
	want.LinuxCount = 5
	want.MacCount = 2
	want.ExtraLabels = "gpu,canary"
	want.ClientID = "Iv1.abc123"
	want.RunnerBase = "~/custom-runners"
	want.CPUS = "2.0"
	want.MemLimit = "4g"
	want.MaxTotal = 7
	want.Image = "myoung34/github-runner:1.0.0-test"

	if c.Org != want.Org || c.LinuxCount != want.LinuxCount || c.MacCount != want.MacCount ||
		c.ExtraLabels != want.ExtraLabels || c.ClientID != want.ClientID ||
		c.RunnerBase != want.RunnerBase || c.CPUS != want.CPUS || c.MemLimit != want.MemLimit ||
		c.MaxTotal != want.MaxTotal || c.Image != want.Image {
		t.Errorf("load mismatch:\n got %+v\nwant %+v", c, want)
	}
}

func TestLoadSupersedesRetiredPerPoolMaximums(t *testing.T) {
	useTempConfig(t)
	if err := os.MkdirAll(configDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	// An install that never saved MAX_COUNT_TOTAL keeps the per-pool keys from
	// before the combined budget. A stale MAX_COUNT_LINUX=8 must not keep
	// capping linux below the shared 10, while a non-numeric value is still an
	// unreadable config.
	conf := "ORG=acme\nLINUX_COUNT=8\nMAX_COUNT_LINUX=8\nMAX_COUNT_MACOS=1\n"
	if err := os.WriteFile(configPath(), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c.MaxTotal != DefaultMaxTotal || c.maxCount() != DefaultMaxTotal {
		t.Errorf("MaxTotal = %d (maxCount %d), want the %d default", c.MaxTotal, c.maxCount(), DefaultMaxTotal)
	}

	if err := os.WriteFile(configPath(), []byte("ORG=acme\nMAX_COUNT_LINUX=eight\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := load(); err == nil {
		t.Error("load accepted a non-numeric retired MAX_COUNT_LINUX")
	}
}

func TestValidateCountsSharedBudget(t *testing.T) {
	c := defaultConfig()
	c.MaxTotal = 10
	for _, tc := range []struct {
		name       string
		linux, mac int
		ok         bool
	}{
		{"current split", 8, 1, true},
		{"budget spent exactly", 9, 1, true},
		{"one pool takes all", 10, 0, true},
		{"over the budget", 9, 2, false},
		{"negative pool", -1, 0, false},
		{"single pool over", 11, 0, false},
	} {
		err := c.validateCounts(tc.linux, tc.mac)
		if tc.ok && err != nil {
			t.Errorf("%s: validateCounts(%d,%d) = %v, want nil", tc.name, tc.linux, tc.mac, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("%s: validateCounts(%d,%d) = nil, want error", tc.name, tc.linux, tc.mac)
		}
	}
}

func TestBudgetRemainingNeverNegative(t *testing.T) {
	cases := []struct {
		name               string
		budget, used, want int
	}{
		{"budget still free", 10, 8, 2},
		{"budget spent", 10, 10, 0},
		{"stored count above a lowered budget", 8, 9, 0},
	}
	for _, tc := range cases {
		if got := budgetRemaining(tc.budget, tc.used); got != tc.want {
			t.Errorf("%s: budgetRemaining(%d,%d) = %d, want %d", tc.name, tc.budget, tc.used, got, tc.want)
		}
	}
	// A hand-edited LINUX_COUNT above MAX_COUNT_TOTAL must still leave the
	// macOS prompt a selectable list, not countOptions(-1) = [].
	if opts := countOptions(budgetRemaining(8, 9)); len(opts) != 1 || opts[0] != "0" {
		t.Errorf("macOS prompt options for budget 8 / linux 9 = %v, want [0]", opts)
	}
}

func TestClampCount(t *testing.T) {
	cases := []struct {
		in, max, want int
	}{
		{3, 10, 3},
		{9, 8, 8},
		{-1, 10, 0},
		{0, 0, 0},
	}
	for _, tc := range cases {
		if got := clampCount(tc.in, tc.max); got != tc.want {
			t.Errorf("clampCount(%d,%d) = %d, want %d", tc.in, tc.max, got, tc.want)
		}
	}
}

func TestLoadIgnoresMalformedLines(t *testing.T) {
	useTempConfig(t)
	if err := os.MkdirAll(configDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	conf := "no-equals-sign\n=\n   \n# only a comment\nORG=  spaced  \n"
	if err := os.WriteFile(configPath(), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c.Org != "spaced" {
		t.Errorf("Org = %q, want trimmed value", c.Org)
	}
}

// A count that is not a number, or a file with no settings at all (empty or
// truncated), must fail the load: reading either as LINUX_COUNT=0 would make
// the supervisor and refresh drop the whole pool.
func TestLoadRejectsUnreadableConfig(t *testing.T) {
	useTempConfig(t)
	if err := os.MkdirAll(configDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, conf := range []string{
		"ORG=acme\nLINUX_COUNT=abc\nMAX_COUNT_MACOS=xyz\n",
		"ORG=acme\nLINUX_COUNT=\n",
		"",
		"# zsh-macos-docker-fleety config — edited by `fleety config`\n",
		"# zsh-macos-docker-fleety config — edited by `fleety config`\nOR",
	} {
		if err := os.WriteFile(configPath(), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
		if c, err := load(); !errors.Is(err, errConfigUnreadable) {
			t.Errorf("load(%q) = %+v, %v; want errConfigUnreadable", conf, c, err)
		}
	}
}

// save replaces fleety.conf in one rename: no temp file is left behind and the
// mode is 0600 even when the file it replaces was wider.
func TestSaveIsAtomic(t *testing.T) {
	useTempConfig(t)
	if err := os.MkdirAll(configDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath(), []byte("ORG=old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := defaultConfig()
	c.Org = "acme"
	c.LinuxCount = 4
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(configDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "fleety.conf" {
		t.Fatalf("config dir holds %v, want only fleety.conf", entries)
	}
	st, err := os.Stat(configPath())
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("mode=%o want 600", st.Mode().Perm())
	}
	got, err := load()
	if err != nil || got.Org != "acme" || got.LinuxCount != 4 {
		t.Fatalf("load after save = %+v, %v", got, err)
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	useTempConfig(t)
	t.Setenv("HOME", "/home/tester")

	want := &Config{
		Org:         "seankoji-com",
		LinuxCount:  3,
		MacCount:    1,
		ExtraLabels: "gpu,canary",
		ClientID:    "Iv1.xyz",
		RunnerBase:  "/home/tester/runners",
		CPUS:        "2.0",
		MemLimit:    "4g",
		MaxTotal:    7,
		Image:       "myoung34/github-runner:test",
	}
	if err := want.save(); err != nil {
		t.Fatalf("save: %v", err)
	}

	// save() must create the config dir on demand.
	if _, err := os.Stat(configDir()); err != nil {
		t.Fatalf("config dir not created: %v", err)
	}

	got, err := load()
	if err != nil {
		t.Fatalf("load after save: %v", err)
	}
	if got.Org != want.Org || got.LinuxCount != want.LinuxCount || got.MacCount != want.MacCount ||
		got.ExtraLabels != want.ExtraLabels || got.ClientID != want.ClientID ||
		got.RunnerBase != want.RunnerBase || got.CPUS != want.CPUS || got.MemLimit != want.MemLimit ||
		got.MaxTotal != want.MaxTotal || got.Image != want.Image {
		t.Errorf("round trip mismatch:\n got %+v\nwant %+v", got, want)
	}
	if got.token != "" {
		t.Errorf("token must never be persisted, got %q", got.token)
	}
}

func TestBaseLabels(t *testing.T) {
	c := defaultConfig()
	cases := []struct{ mode, want string }{
		{"linux", "self-hosted,Linux,ARM64,host-mbp,has-docker"},
		{"macos", "self-hosted,macOS,ARM64,host-mbp"},
	}
	for _, tc := range cases {
		if got := c.baseLabels(tc.mode); got != tc.want {
			t.Errorf("baseLabels(%q) = %q, want %q", tc.mode, got, tc.want)
		}
	}
}

func TestLabelsAppendsExtras(t *testing.T) {
	c := defaultConfig()
	c.ExtraLabels = "gpu,canary"
	if got := c.labels("linux"); got != "self-hosted,Linux,ARM64,host-mbp,has-docker,gpu,canary" {
		t.Errorf("labels(linux) = %q", got)
	}
	if got := c.labels("macos"); got != "self-hosted,macOS,ARM64,host-mbp,gpu,canary" {
		t.Errorf("labels(macos) = %q", got)
	}
	// No extras: exactly the base set.
	c.ExtraLabels = ""
	if got := c.labels("macos"); got != c.baseLabels("macos") {
		t.Errorf("labels without extras = %q, want %q", got, c.baseLabels("macos"))
	}
}

func TestLinuxPoolNeverAdvertisesHasWebGL(t *testing.T) {
	c := defaultConfig()
	// A stale EXTRA_LABELS entry (e.g. the old base labels persisted in
	// fleet.conf) must not reintroduce has-webgl on the Linux pool: OrbStack
	// containers have no GPU, so the label would misroute hardware-WebGL jobs.
	c.ExtraLabels = "has-webgl,gpu"
	if got := c.labels("linux"); got != "self-hosted,Linux,ARM64,host-mbp,has-docker,gpu" {
		t.Errorf("labels(linux) = %q, want has-webgl stripped", got)
	}
	// Explicit native macOS extras still allow has-webgl.
	if got := c.labels("macos"); !strings.Contains(got, "has-webgl") {
		t.Errorf("labels(macos) = %q, want has-webgl retained", got)
	}
}

func TestMaxCountServerPrefix(t *testing.T) {
	c := defaultConfig()
	c.LinuxCount, c.MacCount = 4, 2

	if got := c.countFor("linux"); got != 4 {
		t.Errorf("countFor(linux) = %d", got)
	}
	if got := c.countFor("macos"); got != 2 {
		t.Errorf("countFor(macos) = %d", got)
	}
	// unknown mode falls through to the linux branch, matching the code.
	if got := c.countFor("wat"); got != 4 {
		t.Errorf("countFor(unknown) = %d, want linux count", got)
	}
	// One pool may take the whole shared budget.
	if got := c.maxCount(); got != DefaultMaxTotal {
		t.Errorf("maxCount() = %d, want %d", got, DefaultMaxTotal)
	}
	c.MaxTotal = 9
	if got := c.maxCount(); got != 9 {
		t.Errorf("maxCount() with MaxTotal=9 = %d", got)
	}
	c.MaxTotal = -1
	if got := c.maxCount(); got != 0 {
		t.Errorf("maxCount() with a negative budget = %d, want 0", got)
	}
	if got := c.serverPrefix("linux"); got != "mbp" {
		t.Errorf("serverPrefix(linux) = %q", got)
	}
	if got := c.serverPrefix("macos"); got != "mac" {
		t.Errorf("serverPrefix(macos) = %q", got)
	}
}

func TestDedupeEffectiveLabelSet(t *testing.T) {
	c := defaultConfig()
	// The classic footgun: base labels crept into EXTRA_LABELS.
	c.ExtraLabels = "gpu,self-hosted,Linux"
	got := c.dedupeLabels(c.labels("linux"))
	want := "self-hosted,Linux,ARM64,host-mbp,has-docker,gpu"
	if got != want {
		t.Errorf("dedupeLabels(labels) = %q, want %q", got, want)
	}
}

func TestExtractExtrasPartialOverlap(t *testing.T) {
	c := defaultConfig()
	// User edited the middle of the set: no longer a clean prefix of
	// base+"," — keep the whole string so nothing is silently dropped.
	in := "self-hosted,Linux,gpu,carey-mac"
	if got := c.extractExtras(in); got != in {
		t.Errorf("extractExtras(%q) = %q, want unchanged", in, got)
	}
}

func TestExpandHome(t *testing.T) {
	t.Setenv("HOME", "/home/tester")
	cases := []struct{ in, want string }{
		{"~", "/home/tester"},
		{"~/runners", "/home/tester/runners"},
		{"/abs/path", "/abs/path"},
		{"~other/x", "~other/x"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := expandHome(tc.in); got != tc.want {
			t.Errorf("expandHome(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestConfigFilePathShape(t *testing.T) {
	useTempConfig(t)
	if got := configPath(); !strings.HasSuffix(got, filepath.Join("zsh-macos-docker-fleety", "fleety.conf")) {
		t.Errorf("configPath = %q", got)
	}
}
