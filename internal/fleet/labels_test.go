//go:build darwin || linux

package fleet

import (
	"strings"
	"testing"
)

func TestRetiredLabelsCannotReturnFromSavedExtras(t *testing.T) {
	c := defaultConfig()
	c.ExtraLabels = " carey-mac,CAREY-PC,carey-mac,carey-mac-extra,canary "
	for _, mode := range []string{"linux", "macos"} {
		labels := c.labels(mode)
		for _, label := range strings.Split(labels, ",") {
			if strings.EqualFold(label, "carey-mac") || strings.EqualFold(label, "carey-pc") {
				t.Fatalf("%s registration retained retired label: %s", mode, labels)
			}
		}
		for _, want := range []string{"host-mbp", "carey-mac-extra", "canary"} {
			if !strings.Contains(","+labels+",", ","+want+",") {
				t.Fatalf("%s registration lost %q: %s", mode, want, labels)
			}
		}
	}
}

func TestDedupeLabels(t *testing.T) {
	c := defaultConfig()
	cases := []struct{ in, want string }{
		// base labels duplicated into EXTRA_LABELS (common from past edits)
		{"self-hosted,Linux,ARM64,carey-mac,has-docker,self-hosted,Linux,ARM64,carey-mac,has-docker", "self-hosted,Linux,ARM64,carey-mac,has-docker"},
		{"a, b ,a,c", "a,b,c"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := c.dedupeLabels(tc.in); got != tc.want {
			t.Errorf("dedupeLabels(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestExtractExtras(t *testing.T) {
	c := defaultConfig()
	base := c.baseLabels("linux")
	cases := []struct{ in, want string }{
		{"", ""},                             // blanked — clear extras
		{base, ""},                           // accepted as-is — no extras
		{base + ",gpu,canary", "gpu,canary"}, // appended extras
		{"gpu,canary", "gpu,canary"},         // user replaced the whole field
		{"  " + base + "  ", ""},             // trimmed before compare
	}
	for _, tc := range cases {
		if got := c.extractExtras(tc.in); got != tc.want {
			t.Errorf("extractExtras(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
