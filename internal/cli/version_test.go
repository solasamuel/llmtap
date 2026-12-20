package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// repoFile is a file at the root of the repository. The tests of this
// package run in a scratch directory (see TestMain), so a relative path
// would not find it.
func repoFile(name string) string {
	_, here, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(here), "..", "..", name)
}

// AC10.2.1: a binary from `go install module@version` has no -ldflags, so
// version reads the module version and the commit from the build
// information instead of printing "dev".
func TestVersionFallsBackToBuildInfo(t *testing.T) {
	installed := &debug.BuildInfo{Main: debug.Module{Version: "v0.1.0"}}
	checkout := &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}, Settings: []debug.BuildSetting{
		{Key: "vcs.revision", Value: "0123456789abcdef0123456789abcdef01234567"},
		{Key: "vcs.time", Value: "2026-12-20T10:00:00Z"},
		{Key: "vcs.modified", Value: "true"},
	}}
	for name, tc := range map[string]struct {
		version, commit, date string
		info                  *debug.BuildInfo
		want                  [3]string
	}{
		"release build keeps its flags": {"v1.2.3", "abc1234", "2026-01-01", installed, [3]string{"v1.2.3", "abc1234", "2026-01-01"}},
		"go install of a version":       {"dev", "none", "unknown", installed, [3]string{"v0.1.0", "none", "unknown"}},
		"go build in a checkout":        {"dev", "none", "unknown", checkout, [3]string{"dev", "0123456-dirty", "2026-12-20T10:00:00Z"}},
		"no build information":          {"dev", "none", "unknown", nil, [3]string{"dev", "none", "unknown"}},
	} {
		v, c, d := buildIdentity(tc.version, tc.commit, tc.date, tc.info)
		if got := [3]string{v, c, d}; got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// AC10.2.1: nothing in go.mod stops `go install module@version`.
func TestModuleIsInstallable(t *testing.T) {
	data, err := os.ReadFile(repoFile("go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if f := strings.Fields(line); len(f) > 0 && (f[0] == "replace" || f[0] == "exclude") {
			t.Errorf("go.mod has a %s directive, which go install refuses: %s", f[0], line)
		}
	}
	if !strings.Contains(string(data), "module github.com/solasamuel/llmtap\n") {
		t.Error("the module path changed; the install line in the README must change with it")
	}
}

// AC10.2.2: the release configuration builds the six targets without cgo,
// stamps the version into the variables `llmtap version` prints, and
// writes checksums.
func TestReleaseConfiguration(t *testing.T) {
	data, err := os.ReadFile(repoFile(".goreleaser.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Version int `yaml:"version"`
		Builds  []struct {
			Env     []string `yaml:"env"`
			Goos    []string `yaml:"goos"`
			Goarch  []string `yaml:"goarch"`
			Ldflags []string `yaml:"ldflags"`
			Flags   []string `yaml:"flags"`
		} `yaml:"builds"`
		Checksum struct {
			NameTemplate string `yaml:"name_template"`
		} `yaml:"checksum"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Version != 2 || len(cfg.Builds) != 1 {
		t.Fatalf("version %d with %d builds", cfg.Version, len(cfg.Builds))
	}
	b := cfg.Builds[0]
	if strings.Join(b.Goos, ",") != "darwin,linux,windows" || strings.Join(b.Goarch, ",") != "amd64,arm64" {
		t.Errorf("targets %v x %v", b.Goos, b.Goarch)
	}
	if strings.Join(b.Env, ",") != "CGO_ENABLED=0" {
		t.Errorf("env %v, want cgo off", b.Env)
	}
	flags := strings.Join(b.Ldflags, " ")
	for _, v := range []string{"Version={{", "Commit={{", "Date={{"} {
		if !strings.Contains(flags, "github.com/solasamuel/llmtap/internal/cli."+v) {
			t.Errorf("ldflags do not set %s: %s", v, flags)
		}
	}
	if cfg.Checksum.NameTemplate == "" {
		t.Error("no checksum file is configured")
	}
}

// AC10.2.3: the changelog has an entry for the version being prepared.
func TestChangelogHasTheFirstRelease(t *testing.T) {
	data, err := os.ReadFile(repoFile("CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "## [0.1.0]") && !strings.Contains(string(data), "## [Unreleased]") {
		t.Errorf("no 0.1.0 or Unreleased section:\n%.300s", data)
	}
}
