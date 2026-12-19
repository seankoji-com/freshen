//go:build darwin || linux

package fleet

import (
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
)

// TestRunWithSpinnerFallback: under `go test` stderr is a pipe, not a
// terminal, so runWithSpinner must take the direct-exec path (never gum spin).
func TestRunWithSpinnerFallback(t *testing.T) {
	out, err := runWithSpinner("spinning", t.TempDir(), "sh", "-c", "printf ok")
	if err != nil || out != "ok" {
		t.Errorf("out=%q err=%v, want ok and no error", out, err)
	}

	out, err = runWithSpinner("spinning", t.TempDir(), "sh", "-c", "echo boom; exit 3")
	if err == nil {
		t.Fatal("expected error from failing command")
	}
	if !strings.Contains(out, "boom") {
		t.Errorf("out=%q, want the failing command's output surfaced", out)
	}
}

func TestPromptsRejectRedirectedInput(t *testing.T) {
	input, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer writer.Close()
	prev := os.Stdin
	os.Stdin = input
	defer func() { os.Stdin = prev }()
	t.Setenv("PATH", t.TempDir())
	for _, prompt := range []func() error{
		func() error { _, err := promptChoose("count", []string{"1"}, 0); return err },
		func() error { _, err := promptText("org", "", "", false); return err },
		func() error { return cmdInteractive(&Config{Org: "example"}) },
		func() error { return cmdSetup(&Config{}) },
	} {
		if err := prompt(); err == nil || !strings.Contains(err.Error(), "interactive terminal") {
			t.Fatalf("expected terminal error, got %v", err)
		}
	}
}

func TestCountOptions(t *testing.T) {
	cases := []struct {
		max  int
		want []string
	}{
		{0, []string{"0"}},
		{3, []string{"0", "1", "2", "3"}},
		{8, []string{"0", "1", "2", "3", "4", "5", "6", "7", "8"}},
	}
	for _, tc := range cases {
		if got := countOptions(tc.max); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("countOptions(%d) = %v, want %v", tc.max, got, tc.want)
		}
	}
	// The chosen option's index must equal its numeric value (preselection
	// relies on it), so check a larger set explicitly.
	opts := countOptions(10)
	for i, o := range opts {
		if got := string(rune('0' + i)); i < 10 && o != got {
			t.Errorf("countOptions[%d] = %q, want index==value", i, o)
		}
	}
}

// TestInfoLineFallback: under `go test` stderr is a pipe, not a terminal, so
// infoLine must print the plain text (lipgloss styling is only for real TTYs)
// and never swallow the line.
func TestInfoLineFallback(t *testing.T) {
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	infoLine("expected outcome line")
	os.Stderr = old
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(out); !strings.Contains(got, "expected outcome line") {
		t.Errorf("infoLine fallback output = %q, want the plain text line", got)
	}
}

// TestStateStyle verifies the glyph/style mapping for runner outcome strings.
func TestStateStyle(t *testing.T) {
	cases := []struct {
		state     string
		wantGlyph string
		wantStyle lipgloss.Style
	}{
		{"already running", glyphCheck, sSuccess},
		{"created", glyphBolt, sSuccess},
		{"torn down", glyphDown, sWarn},
		{"failed (see output above)", glyphCross, sFail},
		{"failed to start (check: docker logs ...)", glyphCross, sFail},
		{"still running — teardown may have failed, check above", glyphWarn, sWarn},
		{"something else", glyphDot, sDim},
	}
	for _, tc := range cases {
		glyph, style := stateStyle(tc.state)
		if glyph != tc.wantGlyph {
			t.Errorf("stateStyle(%q) glyph = %q, want %q", tc.state, glyph, tc.wantGlyph)
		}
		// Compare rendered output of the style to verify they use the same color.
		if style.Render("x") != tc.wantStyle.Render("x") {
			t.Errorf("stateStyle(%q) style mismatch", tc.state)
		}
	}
}

// TestEchoCountFallback: under `go test` stderr is a pipe, so echoCount
// must print the plain text line with the glyph, label, and count.
func TestEchoCountFallback(t *testing.T) {
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	echoCount(glyphLinux, "linux runners", 5)
	os.Stderr = old
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	if !strings.Contains(got, "linux runners") || !strings.Contains(got, "5") {
		t.Errorf("echoCount fallback = %q, want label and count", got)
	}
}
