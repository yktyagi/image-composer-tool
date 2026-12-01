package overlay

import (
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
)

const testArmoredKey = `-----BEGIN PGP PUBLIC KEY BLOCK-----
Comment: test

mDMEawmMbhYJKwYBBAHaRw8BAQdA
=Prdy
-----END PGP PUBLIC KEY BLOCK-----
`

const canonicalCdromSources = `Types: deb
URIs: file:///cdrom
Suites: resolute
Components: main restricted
Check-Date: no
Signed-By:
 -----BEGIN PGP PUBLIC KEY BLOCK-----
 .
 mDMEao6BrBYJKwYBBAHaRw8B
 =Prdy
 -----END PGP PUBLIC KEY BLOCK-----
`

func TestCdromSourcesWithKeyReplacesOnlyTheKey(t *testing.T) {
	t.Parallel()
	got := cdromSourcesWithKey(canonicalCdromSources, testArmoredKey)
	for _, keep := range []string{"Types: deb\n", "URIs: file:///cdrom\n", "Suites: resolute\n", "Components: main restricted\n", "Check-Date: no\n"} {
		if !strings.Contains(got, keep) {
			t.Errorf("field %q was lost:\n%s", keep, got)
		}
	}
	if strings.Contains(got, "mDMEao6BrBYJ") {
		t.Errorf("the old key survived:\n%s", got)
	}
	if !strings.Contains(got, " mDMEawmMbhYJKwYBBAHaRw8BAQdA\n") || !strings.HasSuffix(got, " -----END PGP PUBLIC KEY BLOCK-----\n") {
		t.Errorf("the new key is missing or malformed:\n%s", got)
	}
	if strings.Count(got, "Signed-By:") != 1 {
		t.Errorf("want exactly one Signed-By field:\n%s", got)
	}
	if !strings.Contains(got, " .\n") {
		t.Errorf("the blank line in the armored key must be written as ' .':\n%s", got)
	}
	if strings.Contains(got, "Comment:") {
		t.Errorf("armor headers must be dropped from an inline key:\n%s", got)
	}
}

func TestCdromSourcesWithKeyKeepsFieldsAfterTheKey(t *testing.T) {
	t.Parallel()
	existing := "Types: deb\nSigned-By:\n -----BEGIN-----\n old\n -----END-----\nURIs: file:///cdrom\n"
	got := cdromSourcesWithKey(existing, testArmoredKey)
	if !strings.Contains(got, "URIs: file:///cdrom\n") || strings.Contains(got, " old\n") {
		t.Fatalf("got:\n%s", got)
	}
}

func TestPoolSuite(t *testing.T) {
	t.Parallel()
	iso := t.TempDir()
	if got, err := poolSuite(iso, canonicalCdromSources); err != nil || got != "resolute" {
		t.Fatalf("from cdrom.sources: %q, %v", got, err)
	}
	if _, err := poolSuite(iso, ""); err == nil {
		t.Fatal("no cdrom.sources and no dists must be an error")
	}
	for _, s := range []string{"noble"} {
		if err := os.MkdirAll(filepath.Join(iso, "dists", s), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(iso, "dists", s, "Release"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := poolSuite(iso, ""); err != nil || got != "noble" {
		t.Fatalf("from dists: %q, %v", got, err)
	}
	if err := os.MkdirAll(filepath.Join(iso, "dists", "resolute"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(iso, "dists", "resolute", "Release"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := poolSuite(iso, ""); err == nil {
		t.Fatal("two suites and no cdrom.sources is ambiguous and must be an error")
	}
}

func TestPoolSuiteIgnoresTheStableAndUnstableLinks(t *testing.T) {
	t.Parallel()
	iso := t.TempDir()
	if err := os.MkdirAll(filepath.Join(iso, "dists", "resolute"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(iso, "dists", "resolute", "Release"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// A real Ubuntu pool carries these two links to the suite.
	for _, link := range []string{"stable", "unstable"} {
		if err := os.Symlink("resolute", filepath.Join(iso, "dists", link)); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := poolSuite(iso, ""); err != nil || got != "resolute" {
		t.Fatalf("poolSuite = %q, %v; the links are not extra suites", got, err)
	}
}

func TestGrubDropIn(t *testing.T) {
	t.Parallel()
	if got := grubDropIn(nil); got != "" {
		t.Errorf("nil policy = %q", got)
	}
	if got := grubDropIn(&config.OverlayPolicy{}); got != "" {
		t.Errorf("empty policy = %q", got)
	}
	got := grubDropIn(&config.OverlayPolicy{KernelCmdline: "quiet xe.max_vfs=7", GrubDefault: "Advanced options for Ubuntu>Ubuntu, with Linux 7.3-intel"})
	for _, want := range []string{`GRUB_CMDLINE_LINUX="quiet xe.max_vfs=7"` + "\n", `GRUB_DEFAULT="Advanced options for Ubuntu>Ubuntu, with Linux 7.3-intel"` + "\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	only := grubDropIn(&config.OverlayPolicy{GrubDefault: "0"})
	if strings.Contains(only, "GRUB_CMDLINE_LINUX") {
		t.Errorf("a setting the policy does not set must not be written:\n%s", only)
	}
}

func TestRenderAutoinstall(t *testing.T) {
	t.Parallel()
	out, err := renderAutoinstall("ubuntu-desktop-minimal-nvl", "linux-image-7.3-intel", []string{"a=1", "b=2"}, false)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Version int
		Source  struct{ ID string }
		Kernel  struct{ Package string }
		Pkgs    []string `yaml:"packages"`
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Version != 1 || doc.Source.ID != "ubuntu-desktop-minimal-nvl" || doc.Kernel.Package != "linux-image-7.3-intel" || len(doc.Pkgs) != 2 {
		t.Fatalf("doc = %+v\n%s", doc, out)
	}
	noKernel, err := renderAutoinstall("s", "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(noKernel), "kernel") || strings.Contains(string(noKernel), "packages") {
		t.Fatalf("empty sections must be omitted:\n%s", noKernel)
	}
	// The desktop installer takes a partial file as it is.
	if strings.Contains(string(out), "interactive-sections") {
		t.Fatalf("a desktop autoinstall must not set interactive-sections:\n%s", out)
	}
}

// The live-server installer rejects a partial autoinstall file ("neither identity
// nor user-data provided") unless the sections are interactive.
func TestRenderAutoinstallServerIsInteractive(t *testing.T) {
	t.Parallel()
	out, err := renderAutoinstall("ubuntu-server-ict", "linux-image-7.3-intel", []string{"hello=2.10-5build1"}, true)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Interactive []string `yaml:"interactive-sections"`
		Source      struct{ ID string }
		Pkgs        []string `yaml:"packages"`
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Interactive) != 1 || doc.Interactive[0] != "*" || doc.Source.ID != "ubuntu-server-ict" || len(doc.Pkgs) != 1 {
		t.Fatalf("doc = %+v\n%s", doc, out)
	}
}

func installPlan() *ResolutionPlan {
	return &ResolutionPlan{
		Seed: []string{"hello", "build-essential_12.12ubuntu2", "libva*", "linux-image-*-intel", "linux-headers-7.3-intel", "gone"},
		ToInstall: []ResolvedPackage{
			{Name: "hello", Version: "2.10-5build1"},
			{Name: "build-essential", Version: "12.12ubuntu2"},
			{Name: "libva2", Version: "2.24.1"},
			{Name: "libva-drm2", Version: "2.24.1"},
			{Name: "linux-image-7.3-intel", Version: "261014t080608z-resolute1"},
			{Name: "linux-headers-7.3-intel", Version: "261014t080608z-resolute1"},
			{Name: "libdependency1", Version: "9"}, // a dependency, not requested
		},
	}
}

func TestPoolInstallSet(t *testing.T) {
	t.Parallel()
	template := &config.ImageTemplate{OverlayPolicy: &config.OverlayPolicy{
		ReplaceKernel: &config.ReplaceKernel{Package: "linux-image-*-intel"},
	}}
	kernel, pkgs := poolInstallSet(template, installPlan())
	if kernel != "linux-image-7.3-intel" {
		t.Errorf("kernel = %q, want the glob resolved to the concrete package", kernel)
	}
	want := []string{
		"build-essential=12.12ubuntu2",
		"hello=2.10-5build1",
		"libva-drm2=2.24.1",
		"libva2=2.24.1",
		"linux-headers-7.3-intel=261014t080608z-resolute1",
	}
	if strings.Join(pkgs, ",") != strings.Join(want, ",") {
		t.Errorf("packages = %v, want %v (sorted pins, the kernel and dependencies left out)", pkgs, want)
	}
}

func TestPoolInstallSetWithoutAKernelSwap(t *testing.T) {
	t.Parallel()
	kernel, pkgs := poolInstallSet(&config.ImageTemplate{}, installPlan())
	if kernel != "" {
		t.Errorf("kernel = %q, want none", kernel)
	}
	found := false
	for _, p := range pkgs {
		found = found || strings.HasPrefix(p, "linux-image-7.3-intel=")
	}
	if !found {
		t.Errorf("without replaceKernel the kernel package is an ordinary requested package: %v", pkgs)
	}
}

func TestUpdateMD5Sums(t *testing.T) {
	t.Parallel()
	stage := t.TempDir()
	for rel, content := range map[string]string{"casper/install-sources.yaml": "new catalog", "autoinstall.yaml": "ai"} {
		if err := os.MkdirAll(filepath.Join(stage, filepath.Dir(rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stage, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	existing := "d41d8cd98f00b204e9800998ecf8427e  ./.disk/base_installable\n" +
		"00000000000000000000000000000000  ./casper/install-sources.yaml\n"
	out, err := updateMD5Sums([]byte(existing), stage, []string{"casper/install-sources.yaml", "autoinstall.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	sum := func(s string) string { m := md5.Sum([]byte(s)); return hex.EncodeToString(m[:]) }
	want := "d41d8cd98f00b204e9800998ecf8427e  ./.disk/base_installable\n" +
		sum("new catalog") + "  ./casper/install-sources.yaml\n" +
		sum("ai") + "  ./autoinstall.yaml\n"
	if string(out) != want {
		t.Fatalf("md5sum.txt =\n%s\nwant\n%s", out, want)
	}
	if _, err := updateMD5Sums([]byte(existing), stage, []string{"missing"}); err == nil {
		t.Fatal("a file that was not staged must be an error")
	}
}
