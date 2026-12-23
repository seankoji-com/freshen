package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// wingetFixture is a release's checksums.txt with a distinct hash per archive.
var wingetFixture = map[string]string{
	"freshen_1.2.3_darwin_amd64.tar.gz": strings.Repeat("a", 64),
	"freshen_1.2.3_linux_arm64.tar.gz":  strings.Repeat("b", 64),
	"freshen_1.2.3_windows_amd64.zip":   strings.Repeat("c", 64),
	"freshen_1.2.3_windows_arm64.zip":   strings.Repeat("d", 64),
}

func renderWinget(t *testing.T, tag string, omit ...string) (manifest string, err error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("releases are built on Linux; the script is not run from Windows")
	}
	dir := t.TempDir()
	var sums strings.Builder
	for name, sum := range wingetFixture {
		if !slices.Contains(omit, name) {
			sums.WriteString(sum + "  " + name + "\n")
		}
	}
	checksums, out := filepath.Join(dir, "checksums.txt"), filepath.Join(dir, "manifest.yaml")
	if writeErr := os.WriteFile(checksums, []byte(sums.String()), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	cmd := exec.Command("bash", "scripts/winget-manifest.sh", tag, checksums, out)
	cmd.Env = append(os.Environ(), "GITHUB_REPOSITORY=seankoji-com/freshen")
	if output, runErr := cmd.CombinedOutput(); runErr != nil {
		if _, statErr := os.Stat(out); statErr == nil {
			t.Error("a failed run left a manifest behind")
		}
		t.Logf("%s", output)
		return "", runErr
	}
	content, err := os.ReadFile(out)
	return string(content), err
}

// Each installer points at its own archive under the tag and carries that
// archive's hash from checksums.txt.
func TestWingetManifestMatchesChecksums(t *testing.T) {
	manifest, err := renderWinget(t, "v1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(manifest, "\nPackageVersion: 1.2.3\n") {
		t.Errorf("wrong version:\n%s", manifest)
	}
	installer := regexp.MustCompile(`(?s)- Architecture: (\S+)\n.*?InstallerUrl: (\S+)\n\s+InstallerSha256: (\S+)`)
	got := map[string][2]string{}
	for _, m := range installer.FindAllStringSubmatch(manifest, -1) {
		got[m[1]] = [2]string{m[2], m[3]}
	}
	const base = "https://github.com/seankoji-com/freshen/releases/download/v1.2.3/"
	for arch, archive := range map[string]string{"x64": "freshen_1.2.3_windows_amd64.zip", "arm64": "freshen_1.2.3_windows_arm64.zip"} {
		if want := [2]string{base + archive, wingetFixture[archive]}; got[arch] != want {
			t.Errorf("%s installer = %v, want %v", arch, got[arch], want)
		}
	}
	if len(got) != 2 {
		t.Errorf("%d installers, want 2", len(got))
	}
}

// A release without one of the Windows archives, or a tag that does not match
// the archives, fails the script, which stops GoReleaser before it publishes.
func TestWingetManifestRefusesMissingArchive(t *testing.T) {
	if _, err := renderWinget(t, "v1.2.3", "freshen_1.2.3_windows_arm64.zip"); err == nil {
		t.Error("rendered without the arm64 archive")
	}
	if _, err := renderWinget(t, "v9.9.9"); err == nil {
		t.Error("rendered for a tag with no archives")
	}
}

// uncommented returns a YAML file without its comment lines.
func uncommented(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return regexp.MustCompile(`(?m)^\s*#.*\r?\n`).ReplaceAllString(strings.ReplaceAll(string(data), "\r\n", "\n"), "")
}

// Release immutability rejects every asset added after publishing, so GoReleaser
// has to make the manifest and upload it with the archives, while the release
// is still a draft. CI's snapshot build checks the file it makes.
func TestReleaseAttachesWingetManifestBeforePublishing(t *testing.T) {
	config := uncommented(t, ".goreleaser.yaml")
	_, signs, found := strings.Cut(config, "\nsigns:\n")
	if !found {
		t.Fatal(".goreleaser.yaml does not generate the winget manifest")
	}
	for _, want := range []string{"artifacts: checksum", "cmd: scripts/winget-manifest.sh", "signature: SeanKoji.Freshen.yaml"} {
		if !strings.Contains(signs, want) {
			t.Errorf(".goreleaser.yaml signs lacks %q", want)
		}
	}

	workflow := uncommented(t, ".github/workflows/release.yml")
	_, after, found := strings.Cut(workflow, "uses: goreleaser/goreleaser-action@")
	if !found {
		t.Fatal("release.yml does not run GoReleaser")
	}
	if strings.Contains(after, "gh release") || strings.Contains(after, "\n      - ") {
		t.Errorf("release.yml has a step after GoReleaser publishes the immutable release:\n%s", after)
	}
}
