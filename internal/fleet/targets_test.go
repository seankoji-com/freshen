//go:build darwin || linux

package fleet

import (
	"slices"
	"testing"
)

func TestTargetsRespectOwnerAndBudget(t *testing.T) {
	useTempConfig(t)
	c := defaultConfig()
	c.Org = "Lab"
	c.LinuxCount, c.MacCount = 2, 1
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	d, m := Targets("lab")
	if !slices.Equal(d, []string{"mbp-linux-alpha", "mbp-linux-beta"}) || !slices.Equal(m, []string{"mbp-macos-alpha"}) {
		t.Fatal(d, m)
	}
	if a, b := Targets("another"); len(a)+len(b) != 0 {
		t.Fatal("cross-org targets")
	}
	c.LinuxCount = 100
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	if a, b := Targets("lab"); len(a)+len(b) != 0 {
		t.Fatal("invalid targets")
	}
}
