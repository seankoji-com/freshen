//go:build darwin || linux

package fleet

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-isatty"
)

// ─── Color palette (ANSI 256) ───────────────────────────────────────────────

const (
	colorBrand   = "212" // hot pink — primary
	colorAccent  = "99"  // purple — secondary
	colorBorder  = "57"  // deep purple — borders & frames
	colorSuccess = "78"  // green — healthy / created
	colorWarning = "214" // amber — warnings / torn down
	colorError   = "196" // red — failures
	colorInfo    = "75"  // sky blue — informational
	colorDim     = "240" // gray — muted / secondary text
	colorWhite   = "255" // bright white — emphasis
)

// ─── Nerd Font glyphs (requires a patched font) ────────────────────────────

const (
	glyphLinux  = "\ue712" // nf-dev-linux
	glyphMac    = "\ue711" // nf-dev-apple
	glyphDocker = "\uf308" // nf-linux-docker
	glyphGitHub = "\uf09b" // nf-fa-github
	glyphCheck  = "\uf00c" // nf-fa-check
	glyphCross  = "\uf00d" // nf-fa-times
	glyphGear   = "\uf013" // nf-fa-cog
	glyphKey    = "\uf084" // nf-fa-key
	glyphRocket = "\uf135" // nf-fa-rocket
	glyphServer = "\uf233" // nf-fa-server
	glyphTag    = "\uf02b" // nf-fa-tag
	glyphOrg    = "\uf0c0" // nf-fa-users
	glyphBolt   = "\uf0e7" // nf-fa-bolt
	glyphInfo   = "\uf05a" // nf-fa-info_circle
	glyphWarn   = "\uf071" // nf-fa-exclamation_triangle
	glyphLink   = "\uf0c1" // nf-fa-link
	glyphSave   = "\uf0c7" // nf-fa-save
	glyphDown   = "\uf063" // nf-fa-arrow_down
	glyphCircle = "\uf111" // nf-fa-circle
	glyphDot    = "\uf444" // nf-oct-dot_fill
	glyphShield = "\uf132" // nf-fa-shield
	glyphCPU    = "\uf2db" // nf-fa-microchip
	glyphMemory = "\uf538" // nf-mdi-memory
	glyphImage  = "\uf03e" // nf-fa-image
	glyphFolder = "\uf07b" // nf-fa-folder
)

// ─── Lipgloss styles ───────────────────────────────────────────────────────

var (
	sBrand   = lipgloss.NewStyle().Foreground(lipgloss.Color(colorBrand))
	sAccent  = lipgloss.NewStyle().Foreground(lipgloss.Color(colorAccent))
	sSuccess = lipgloss.NewStyle().Foreground(lipgloss.Color(colorSuccess))
	sWarn    = lipgloss.NewStyle().Foreground(lipgloss.Color(colorWarning))
	sFail    = lipgloss.NewStyle().Foreground(lipgloss.Color(colorError))
	sInfo    = lipgloss.NewStyle().Foreground(lipgloss.Color(colorInfo))
	sDim     = lipgloss.NewStyle().Foreground(lipgloss.Color(colorDim))
	sWhite   = lipgloss.NewStyle().Foreground(lipgloss.Color(colorWhite)).Bold(true)

	sTitleBox = lipgloss.NewStyle().
			Foreground(lipgloss.Color(colorBrand)).
			Border(lipgloss.DoubleBorder()).
			BorderForeground(lipgloss.Color(colorBorder)).
			Align(lipgloss.Center).
			Bold(true).
			Width(52).
			Padding(1, 4).
			Margin(1, 2)

	sSection = lipgloss.NewStyle().
			Foreground(lipgloss.Color(colorBrand)).
			Bold(true)

	sConfigKey = lipgloss.NewStyle().
			Foreground(lipgloss.Color(colorWhite)).
			Bold(true).
			Width(22)

	sConfigVal = lipgloss.NewStyle().
			Foreground(lipgloss.Color(colorDim))

	sConfigIcon = lipgloss.NewStyle().
			Foreground(lipgloss.Color(colorAccent)).
			Width(4)

	sCodeBox = lipgloss.NewStyle().
			Foreground(lipgloss.Color(colorWhite)).
			Background(lipgloss.Color("236")).
			Bold(true).
			Padding(1, 6).
			Margin(1, 6).
			Align(lipgloss.Center)

	sDivider = lipgloss.NewStyle().
			Foreground(lipgloss.Color(colorBorder))
)

// ─── TTY detection ──────────────────────────────────────────────────────────

// isTTY reports whether stderr is connected to an interactive terminal.
func isTTY() bool {
	return isatty.IsTerminal(os.Stderr.Fd())
}

// ─── gum wrappers (interactive prompts) ─────────────────────────────────────

// gumOutput runs gum in capture mode (no terminal control) and returns trimmed
// stdout. Used for widgets that emit a value line like `gum choose`.
func gumOutput(args ...string) (string, error) {
	if err := checkGum(); err != nil {
		return "", err
	}
	cmd := exec.Command("gum", args...)
	cmd.Stdin = os.Stdin
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return "", fmt.Errorf("gum %s: %s", strings.Join(args, " "), strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func checkGum() error {
	if !isatty.IsTerminal(os.Stdin.Fd()) || !isTTY() {
		return fmt.Errorf("fleet prompts require an interactive terminal on stdin and stderr")
	}
	if _, err := exec.LookPath("gum"); err != nil {
		return fmt.Errorf("fleet prompts require gum on PATH (brew install gum): %w", err)
	}
	return nil
}

// promptText asks for a single-line value with themed styling, optionally
// prefilled and optionally masked (for secrets).
func promptText(header, placeholder, prefill string, password bool) (string, error) {
	args := []string{"input",
		"--header", header,
		"--placeholder", placeholder,
		"--header.foreground", colorBrand,
		"--prompt.foreground", colorAccent,
		"--cursor.foreground", colorBrand,
		"--width", "60",
	}
	if prefill != "" {
		args = append(args, "--value", prefill)
	}
	if password {
		args = append(args, "--password")
	}
	return gumOutput(args...)
}

// promptChoose presents a single-select list with themed styling. `selected`
// is the 0-based index to preselect (-1 for none).
func promptChoose(header string, options []string, selected int) (string, error) {
	args := []string{"choose",
		"--header", header,
		"--height", fmt.Sprint(len(options) + 2),
		"--header.foreground", colorBrand,
		"--cursor.foreground", colorBrand,
		"--selected.foreground", colorWhite,
		"--cursor-prefix", " ▸ ",
		"--unselected-prefix", "   ",
	}
	if selected >= 0 {
		args = append(args, "--selected", fmt.Sprint(selected))
	}
	return gumOutput(append(args, options...)...)
}

// countOptions builds the "0".."max" options for a pool's runner-count prompt.
// The index of each option equals its value, so preselection is just the count.
func countOptions(max int) []string {
	opts := make([]string, 0, max+1)
	for i := 0; i <= max; i++ {
		opts = append(opts, strconv.Itoa(i))
	}
	return opts
}

// ─── Title & section headers ────────────────────────────────────────────────

// titleHeader renders the branded box at the top of an interactive `fleety`
// run, with rocket glyph, spaced-out title, and a dim tagline.
func titleHeader() {
	if !isTTY() {
		fmt.Fprintln(os.Stderr, "FRESHEN FLEET — manage your local GitHub Actions runners")
		return
	}
	title := glyphRocket + "  F R E S H E N   ·   F L E E T"
	tagline := sDim.Render("manage your GitHub Actions runner fleet")
	fmt.Fprintln(os.Stderr, sTitleBox.Render(title+"\n"+tagline))
}

// sectionHeader renders a bold section heading with icon and a divider rule.
func sectionHeader(icon, text string) {
	if !isTTY() {
		fmt.Fprintf(os.Stderr, "\n%s %s\n", icon, text)
		return
	}
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, "  "+sAccent.Render(icon)+" "+sSection.Render(text))
	fmt.Fprintln(os.Stderr, "  "+sDivider.Render(strings.Repeat("─", 48)))
}

// ─── Styled output lines ───────────────────────────────────────────────────

// echoAnswer prints the value just picked, with a green check glyph. gum
// clears its own prompt UI after each answer, so without this echo the user
// would never see earlier answers once later prompts draw.
func echoAnswer(line string) {
	if !isTTY() {
		fmt.Fprintln(os.Stderr, line)
		return
	}
	fmt.Fprintln(os.Stderr, "  "+sSuccess.Render(glyphCheck)+" "+line)
}

// echoCount prints one pool's chosen count with its nerdfont glyph and label,
// styled when a terminal is present.
func echoCount(glyph, label string, n int) {
	if !isTTY() {
		fmt.Fprintf(os.Stderr, "%s %s: %d\n", glyph, label, n)
		return
	}
	fmt.Fprintln(os.Stderr,
		"  "+sBrand.Render(glyph)+" "+
			sDim.Render(label+": ")+
			sWhite.Render(strconv.Itoa(n)))
}

// infoLine renders one informational outcome with a blue info glyph.
func infoLine(text string) {
	if !isTTY() {
		fmt.Fprintln(os.Stderr, text)
		return
	}
	fmt.Fprintln(os.Stderr, "  "+sInfo.Render(glyphInfo)+" "+sBrand.Render(text))
}

// ─── Code box (for device flow codes, prominent values) ────────────────────

// codeBox renders a value prominently inside a padded, lightly-backgrounded
// box — used for the OAuth device-flow one-time code.
func codeBox(code string) {
	if !isTTY() {
		fmt.Fprintf(os.Stderr, "  code: %s\n", code)
		return
	}
	fmt.Fprintln(os.Stderr, sCodeBox.Render(code))
}

// ─── Config display ─────────────────────────────────────────────────────────

type configRow struct {
	icon  string
	key   string
	value string
}

// printConfigStyled renders the config as an icon-aligned key/value display.
// Falls back to plain k=v when stderr is not a terminal.
func printConfigStyled(cfg *Config) {
	rows := []configRow{
		{glyphOrg, "ORG", cfg.Org},
		{glyphDocker, "LINUX_COUNT", strconv.Itoa(cfg.LinuxCount)},
		{glyphMac, "MACOS_COUNT", strconv.Itoa(cfg.MacCount)},
		{glyphTag, "EXTRA_LABELS", cfg.ExtraLabels},
		{glyphKey, "GITHUB_CLIENT_ID", cfg.ClientID},
		{glyphFolder, "RUNNER_BASE", cfg.RunnerBase},
		{glyphCPU, "CPUS", cfg.CPUS},
		{glyphMemory, "MEM_LIMIT", cfg.MemLimit},
		{glyphServer, "MAX_COUNT_TOTAL", strconv.Itoa(cfg.MaxTotal)},
		{glyphImage, "IMAGE", cfg.Image},
	}

	if !isTTY() {
		for _, r := range rows {
			fmt.Fprintf(os.Stderr, "%s=%s\n", r.key, r.value)
		}
		return
	}

	for _, r := range rows {
		fmt.Fprintln(os.Stderr,
			"  "+sConfigIcon.Render(r.icon)+
				sConfigKey.Render(r.key)+
				sConfigVal.Render(r.value))
	}
}

// ─── Pool summary rendering ────────────────────────────────────────────────

// stateStyle returns the glyph and lipgloss style for a runner outcome string.
func stateStyle(state string) (string, lipgloss.Style) {
	switch {
	case state == "already running":
		return glyphCheck, sSuccess
	case state == "created":
		return glyphBolt, sSuccess
	case state == "torn down":
		return glyphDown, sWarn
	case strings.Contains(state, "still running"):
		return glyphWarn, sWarn
	case strings.HasPrefix(state, "failed") || strings.Contains(state, "failed"):
		return glyphCross, sFail
	default:
		return glyphDot, sDim
	}
}

// renderPoolRow prints a single runner's outcome: a state glyph in color,
// the runner letter in white, and the state description.
func renderPoolRow(letter, state string) {
	if !isTTY() {
		fmt.Fprintf(os.Stderr, "  %s: %s\n", letter, state)
		return
	}
	glyph, style := stateStyle(state)
	fmt.Fprintln(os.Stderr,
		"    "+style.Render(glyph)+" "+
			sWhite.Render(letter)+" "+
			sDim.Render("· ")+
			style.Render(state))
}

// renderPool prints every wanted runner's outcome, then any excess runners
// that were reported but no longer wanted (torn down / still running).
func renderPool(wanted []string, res *ReconcileResult) {
	if res == nil || len(res.Outcomes) == 0 {
		return
	}
	for _, letter := range wanted {
		renderPoolRow(letter, res.Outcomes[letter])
	}
	for _, letter := range Letters {
		if v, ok := res.Outcomes[letter]; ok && !containsStr(wanted, letter) {
			renderPoolRow(letter, v)
		}
	}
}

// ─── Status display ─────────────────────────────────────────────────────────

// statusKV renders one config key/value line in the status dashboard.
func statusKV(icon, key, value string) {
	if !isTTY() {
		fmt.Fprintf(os.Stderr, "  %s: %s\n", key, value)
		return
	}
	fmt.Fprintln(os.Stderr,
		"  "+sConfigIcon.Render(icon)+
			sConfigKey.Render(key)+
			sConfigVal.Render(value))
}

// statusPool renders a pool's running runners as a dot-separated pill row,
// or "none" in dim when the pool is empty.
func statusPool(name string, running []string, glyph string) {
	if !isTTY() {
		if len(running) == 0 {
			fmt.Fprintf(os.Stderr, "%s runners: none\n", name)
		} else {
			fmt.Fprintf(os.Stderr, "%s runners: %s\n", name, strings.Join(running, ", "))
		}
		return
	}

	label := "  " + sAccent.Render(glyph) + " " + sWhite.Render(name) + " "
	if len(running) == 0 {
		fmt.Fprintln(os.Stderr, label+sDim.Render("none"))
		return
	}

	var pills []string
	for _, r := range running {
		pills = append(pills, sSuccess.Render(glyphCircle)+" "+sWhite.Render(r))
	}
	fmt.Fprintln(os.Stderr, label+strings.Join(pills, sDim.Render(" · ")))
}

// ─── gum format (markdown rendering) ───────────────────────────────────────

// ─── Spinner wrapper ────────────────────────────────────────────────────────

// runWithSpinner executes a command under `gum spin --spinner dot` (themed)
// when stderr is a terminal. Without a TTY or gum, the command runs directly.
func runWithSpinner(title, dir string, args ...string) (string, error) {
	run := func() (string, error) {
		out, err := runTimed(composeTimeout, dir, true, args[0], args[1:]...)
		return strings.TrimSpace(string(out)), err
	}
	if !isTTY() {
		return run()
	}
	if _, err := exec.LookPath("gum"); err != nil {
		infoLine(title + " (no spinner, gum unavailable on PATH)")
		return run()
	}
	spinArgs := append([]string{"spin", "--spinner", "dot",
		"--spinner.foreground", colorBrand,
		"--title", title, "--show-error", "--"}, args...)
	// spinner frames go to gum's stderr (the terminal)
	out, err := runTimed(composeTimeout, dir, false, "gum", spinArgs...)
	if err != nil {
		var errBuf strings.Builder
		if len(out) > 0 {
			errBuf.WriteString(string(out))
		}
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			if errBuf.Len() > 0 {
				errBuf.WriteString("\n")
			}
			errBuf.WriteString(ansi.Strip(string(ee.Stderr)))
		}
		if errBuf.Len() > 0 {
			return strings.TrimSpace(errBuf.String()), err
		}
	}
	return strings.TrimSpace(string(out)), err
}
