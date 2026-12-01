package overlay

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
)

// isoBuilderRig wires an ISOBuilder to fakes for everything that needs root or a
// real ISO, and records what the pipeline did.
type isoBuilderRig struct {
	t       *testing.T
	b       *ISOBuilder
	mounts  *fakeISOMounts
	calls   []string
	staged  map[string]string // staged file -> content, captured when the ISO is written
	removed []string          // packages the install stage was asked to remove
	failAt  string            // build stage that fails
}

func (r *isoBuilderRig) note(s string) { r.calls = append(r.calls, s) }

func newISOBuilderRig(t *testing.T) *isoBuilderRig {
	t.Helper()
	sandbox := sandboxDirs(t)
	seams := saveBuilderSeams()
	origSquash, origRepack, origControl, origVerify := isoSquashFn, isoRepackFn, debControlFn, poolVerifyFn
	t.Cleanup(func() {
		seams.restore()
		isoSquashFn, isoRepackFn, debControlFn, poolVerifyFn = origSquash, origRepack, origControl, origVerify
	})

	r := &isoBuilderRig{t: t, staged: map[string]string{}}
	r.mounts = &fakeISOMounts{files: desktopISOFiles(t)}
	installFakeISOMounts(t, r.mounts)
	populate := isoMountFn
	isoMountFn = func(target, dir, flags string) error {
		if err := populate(target, dir, flags); err != nil {
			return err
		}
		if strings.Contains(flags, "iso9660") {
			writeFakeISOPool(t, dir)
		}
		return nil
	}

	isoPath := filepath.Join(sandbox, "ubuntu.iso")
	if err := os.WriteFile(isoPath, []byte("iso"), 0o644); err != nil {
		t.Fatal(err)
	}
	tmpl := &config.ImageTemplate{
		Image:        config.ImageInfo{Name: "nvl-iso", Version: "1.0"},
		Target:       config.TargetInfo{OS: "ubuntu", Dist: "ubuntu26", Arch: "x86_64", ImageType: "iso"},
		SystemConfig: config.SystemConfig{Name: "nvl-iso"},
		Baseline: &config.Baseline{
			Mode:   config.BaselineModeOverlay,
			Source: &config.BaselineSource{Path: isoPath, Format: config.BaselineFormatISO},
		},
		OverlayPolicy: &config.OverlayPolicy{
			ReplaceKernel: &config.ReplaceKernel{Package: "linux-image-*-intel"},
			KernelCmdline: "quiet",
		},
	}
	b, err := NewISOBuilder(tmpl)
	if err != nil {
		t.Fatal(err)
	}
	r.b = b
	r.installSeams(sandbox)
	return r
}

// writeFakeISOPool adds an apt pool and a checksum list to a mounted fake ISO.
func writeFakeISOPool(t *testing.T, dir string) {
	t.Helper()
	suite := filepath.Join(dir, "dists", "resolute")
	if err := os.MkdirAll(filepath.Join(suite, "main", "binary-amd64"), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		filepath.Join(suite, "Release"):             testPoolRelease,
		filepath.Join(suite, poolIndexRelPath):      testPoolIndex,
		filepath.Join(dir, "md5sum.txt"):            "d41d8cd98f00b204e9800998ecf8427e  ./.disk/info\n",
		filepath.Join(dir, "casper", "other.stuff"): "x",
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func (r *isoBuilderRig) installSeams(sandbox string) {
	t := r.t
	debDir := filepath.Join(sandbox, "debs")
	if err := os.MkdirAll(debDir, 0o755); err != nil {
		t.Fatal(err)
	}
	plan := &ResolutionPlan{
		DownloadDir: debDir,
		Seed:        []string{"hello", "linux-image-*-intel"},
		ToInstall: []ResolvedPackage{
			{Name: "libgreet1", Version: "1", Arch: "amd64", URL: "http://r/libgreet1_1_amd64.deb"},
			{Name: "hello", Version: "2.10", Arch: "amd64", URL: "http://r/hello_2.10_amd64.deb"},
			{Name: "linux-image-7.3-intel", Version: "7.3.1", Arch: "amd64", URL: "http://r/linux-image-7.3-intel_7.3.1_amd64.deb"},
		},
	}
	for _, p := range plan.ToInstall {
		name, _ := artifactFileFor(p)
		if err := os.WriteFile(filepath.Join(debDir, name), []byte("deb "+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	debControlFn = func(path string) (string, error) {
		name := strings.SplitN(filepath.Base(path), "_", 2)[0]
		return "Package: " + name + "\nVersion: 1\nArchitecture: amd64\n", nil
	}

	builderDetectFn = func(root string, _ config.TargetInfo) (*BaselineInfo, []BaselinePackage, error) {
		r.note("detect:" + filepath.Base(root))
		return &BaselineInfo{OS: "ubuntu", Version: "26.04", PackageManager: PackageManagerAPT, PackageType: pkgTypeDeb}, nil, nil
	}
	builderValidateUsersFn = func(*config.ImageTemplate, string) error { r.note("validateUsers"); return nil }
	builderResolveFn = func(*config.ImageTemplate, *BaselineInfo, []BaselinePackage) (*ResolutionPlan, error) {
		r.note("resolve")
		return plan, nil
	}
	builderPreflightFn = func(*BaselineInfo, []BaselinePackage, *ResolutionPlan, *config.OverlayPolicy) (*PreflightReport, error) {
		r.note("preflight")
		return &PreflightReport{ToRemove: []string{"linux-image-7.0.0-30-generic"}}, nil
	}
	builderPrintPlanFn = func(*PackageStats) {}
	builderInstallFn = func(_ *BaselineInfo, _ string, p *ResolutionPlan, rep *PreflightReport) (*InstallResult, error) {
		r.note("install")
		if len(p.ToInstall) != 0 {
			t.Errorf("the ISO overlay must only remove from the root, but was asked to install %d package(s)", len(p.ToInstall))
		}
		r.removed = rep.ToRemove
		return &InstallResult{}, r.stageErr("install")
	}
	builderCreateUsersFn = func(*config.ImageTemplate, string) error { r.note("users"); return nil }
	builderConfigureFn = func(*config.ImageTemplate, string) error { r.note("configure"); return r.stageErr("configure") }
	builderProxyFn = func(string, config.ProxyConfig) error { r.note("proxy"); return nil }
	builderAddFilesFn = func(_ *config.ImageTemplate, _ string, stage string) error { r.note("addFiles:" + stage); return nil }
	builderRegenBootFn = func(*config.ImageTemplate, *BaselineInfo, string, *InstallResult, *ResolutionPlan, bool) error {
		t.Error("the ISO overlay must not regenerate the boot files of the live root")
		return nil
	}
	builderGrubRegenFn = func(*config.ImageTemplate, *BaselineInfo, string) error {
		t.Error("the ISO overlay must not regenerate GRUB of the live root")
		return nil
	}
	builderResizeFn = func(*config.ImageTemplate, *Context, *Layout, *ResolutionPlan) error {
		t.Error("the ISO overlay has no disk to resize")
		return nil
	}
	builderSBOMFn = func(*config.ImageTemplate, *BaselineInfo, string, *ResolutionPlan, *PreflightReport) (*overlaySBOMArtifacts, error) {
		r.note("sbom")
		delta := filepath.Join(sandbox, "delta.json")
		if err := os.WriteFile(delta, []byte("{}"), 0o644); err != nil {
			return nil, err
		}
		return &overlaySBOMArtifacts{deltaPath: delta, completeIsDeltaOnly: true}, nil
	}
	isoSquashFn = func(src, dst string) error {
		r.note("squash:" + filepath.Base(src))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return os.WriteFile(dst, []byte("layer"), 0o644)
	}
	poolVerifyFn = func(*ISOBuilder) error { r.note("verifyPool"); return r.stageErr("verifyPool") }
	isoRepackFn = func(orig, tree, out string) error {
		r.note("repack")
		r.captureStage()
		return os.WriteFile(out, []byte("iso"), 0o644)
	}
}

func (r *isoBuilderRig) stageErr(stage string) error {
	if r.failAt == stage {
		return errors.New(stage + " failed")
	}
	return nil
}

// captureStage records the staged files before the workspace is cleaned up.
func (r *isoBuilderRig) captureStage() {
	err := filepath.Walk(r.b.stage, func(p string, info os.FileInfo, werr error) error {
		if werr != nil || info.IsDir() {
			return werr
		}
		rel, _ := filepath.Rel(r.b.stage, p)
		data, rerr := os.ReadFile(p)
		r.staged[filepath.ToSlash(rel)] = string(data)
		return rerr
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

func TestISOBuilderBuildsAnISO(t *testing.T) {
	r := newISOBuilderRig(t)
	b := r.b
	if err := b.Preprocess(); err != nil {
		t.Fatalf("Preprocess: %v", err)
	}
	if err := b.Build(); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if err := b.Postprocess(nil); err != nil {
		t.Fatalf("Postprocess: %v", err)
	}

	wantCalls := []string{
		"detect:root", "validateUsers", "resolve", "preflight",
		"install", "users", "configure", "addFiles:pre-initramfs", "addFiles:",
		"sbom", "squash:upper", "verifyPool", "repack",
	}
	got := strings.Join(r.calls, ",")
	if got != strings.Join(wantCalls, ",") {
		t.Errorf("stage order = %s\nwant %s", got, strings.Join(wantCalls, ","))
	}
	if len(r.removed) != 1 || r.removed[0] != "linux-image-7.0.0-30-generic" {
		t.Errorf("removed = %v, want the stock kernel passed to the removal", r.removed)
	}

	final := filepath.Join(filepath.Dir(b.emittedArtifact), "nvl-iso-1.0.iso")
	if b.emittedArtifact != final {
		t.Fatalf("artifact = %q, want %q", b.emittedArtifact, final)
	}
	if _, err := os.Stat(final); err != nil {
		t.Fatalf("the ISO was not placed in the build directory: %v", err)
	}
	if _, err := os.Stat(strings.TrimSuffix(final, ".iso") + overlayDeltaSBOMSuffix); err != nil {
		t.Errorf("the delta SBOM sidecar is missing: %v", err)
	}

	r.checkStage(t)
	if len(r.mounts.mounts) != len(r.mounts.unmounts) || len(b.session.mounted) != 0 {
		t.Errorf("%d mounts but %d unmounts, %d still mounted", len(r.mounts.mounts), len(r.mounts.unmounts), len(b.session.mounted))
	}
	if _, err := os.Stat(b.session.dir); !os.IsNotExist(err) {
		t.Errorf("the session workspace must be removed after a successful build: %v", err)
	}
}

// checkStage checks the files the overlay adds to the ISO.
func (r *isoBuilderRig) checkStage(t *testing.T) {
	t.Helper()
	for _, rel := range []string{
		"casper/minimal.en.ict.squashfs",
		"pool/main/h/hello/hello_2.10_amd64.deb",
		"pool/main/libg/libgreet1/libgreet1_1_amd64.deb",
		"pool/main/l/linux-image-7.3-intel/linux-image-7.3-intel_7.3.1_amd64.deb",
		"dists/resolute/Release",
		"dists/resolute/Release.gpg",
	} {
		if _, ok := r.staged[rel]; !ok {
			t.Errorf("%s was not staged; staged: %v", rel, keys(r.staged))
		}
	}
	if !strings.HasPrefix(r.staged["dists/resolute/Release.gpg"], "-----BEGIN PGP SIGNATURE-----") {
		t.Errorf("Release.gpg must be an armored signature, got %q", r.staged["dists/resolute/Release.gpg"])
	}
	catalog := r.staged["casper/install-sources.yaml"]
	if !strings.Contains(catalog, "minimal.en.ict.squashfs") || !strings.Contains(catalog, "linux-image-7.3-intel") {
		t.Errorf("install-sources.yaml does not register the layer and the kernel:\n%s", catalog)
	}
	autoinstall := r.staged["autoinstall.yaml"]
	for _, want := range []string{"linux-image-7.3-intel", "hello=2.10"} {
		if !strings.Contains(autoinstall, want) {
			t.Errorf("autoinstall.yaml lacks %q:\n%s", want, autoinstall)
		}
	}
	if strings.Contains(autoinstall, "interactive-sections") {
		t.Errorf("a desktop ISO's autoinstall.yaml must not set interactive-sections:\n%s", autoinstall)
	}
	if strings.Contains(autoinstall, "libgreet1") {
		t.Errorf("a dependency must not be pinned in autoinstall.yaml:\n%s", autoinstall)
	}
	md5s := r.staged["md5sum.txt"]
	for _, want := range []string{"./.disk/info", "./autoinstall.yaml", "./casper/minimal.en.ict.squashfs", "./dists/resolute/Release.gpg"} {
		if !strings.Contains(md5s, want) {
			t.Errorf("md5sum.txt lacks %s:\n%s", want, md5s)
		}
	}
	if strings.Contains(md5s, "md5sum.txt") {
		t.Errorf("md5sum.txt must not list itself:\n%s", md5s)
	}
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestISOBuilderWritesTheGrubDropInAndTrustedSources(t *testing.T) {
	r := newISOBuilderRig(t)
	if err := r.b.Preprocess(); err != nil {
		t.Fatal(err)
	}
	if err := r.b.Build(); err != nil {
		t.Fatal(err)
	}
	root := r.b.root()
	drop, err := os.ReadFile(filepath.Join(root, isoGrubDropInRel))
	if err != nil || !strings.Contains(string(drop), `GRUB_CMDLINE_LINUX="quiet"`) {
		t.Errorf("grub drop-in = %q, %v", drop, err)
	}
	// This ISO ships no cdrom.sources (like Ubuntu 24.04): its installer writes the
	// pool's source without a Signed-By, so the key goes to trusted.gpg.d, and no
	// cdrom.sources is invented (the installed system would keep a dangling source).
	key, err := os.ReadFile(filepath.Join(root, isoTrustedKeyRel))
	if err != nil || !strings.Contains(string(key), "BEGIN PGP PUBLIC KEY BLOCK") {
		t.Errorf("trusted key = %q, %v", key, err)
	}
	if _, err := os.Stat(filepath.Join(root, isoCdromSourcesRel)); !os.IsNotExist(err) {
		t.Errorf("cdrom.sources must not be created for an ISO that has none: %v", err)
	}
	if err := r.b.Postprocess(nil); err != nil {
		t.Fatal(err)
	}
}

// An ISO that ships cdrom.sources (like Ubuntu 26.04) keeps trusting the pool
// through that file's Signed-By.
func TestISOBuilderReplacesTheSignedByOfTheISOsCdromSources(t *testing.T) {
	r := newISOBuilderRig(t)
	if err := r.b.Preprocess(); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(r.b.root(), isoCdromSourcesRel)
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("Types: deb\nURIs: file:///cdrom\nSuites: resolute\nComponents: main restricted\nSigned-By:\n old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.b.Build(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(src)
	if err != nil || !strings.Contains(string(got), "BEGIN PGP PUBLIC KEY BLOCK") || strings.Contains(string(got), " old\n") || !strings.Contains(string(got), "Suites: resolute") {
		t.Errorf("cdrom.sources = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(r.b.root(), isoTrustedKeyRel)); !os.IsNotExist(err) {
		t.Errorf("the key must not also be trusted unscoped when cdrom.sources scopes it: %v", err)
	}
	if err := r.b.Postprocess(nil); err != nil {
		t.Fatal(err)
	}
}

func TestISOBuilderFailedBuildEmitsNothingAndReleasesTheMounts(t *testing.T) {
	r := newISOBuilderRig(t)
	r.failAt = "configure"
	b := r.b
	if err := b.Preprocess(); err != nil {
		t.Fatal(err)
	}
	buildErr := b.Build()
	if buildErr == nil || !strings.Contains(buildErr.Error(), "configure failed") {
		t.Fatalf("Build error = %v", buildErr)
	}
	if err := b.Postprocess(buildErr); err != nil {
		t.Fatalf("Postprocess after a failed build = %v, want the cleanup to succeed", err)
	}
	for _, c := range r.calls {
		if c == "repack" || c == "sbom" {
			t.Errorf("%s ran after a failed build", c)
		}
	}
	if b.emittedArtifact != "" {
		t.Errorf("emitted %q after a failed build", b.emittedArtifact)
	}
	if len(b.session.mounted) != 0 {
		t.Errorf("mounts left: %v", b.session.mounted)
	}
}

func TestISOBuilderPostprocessSurfacesAnUnmountFailure(t *testing.T) {
	r := newISOBuilderRig(t)
	r.mounts.failUmnt = "/iso"
	b := r.b
	if err := b.Preprocess(); err != nil {
		t.Fatal(err)
	}
	buildErr := errors.New("build broke")
	err := b.Postprocess(buildErr)
	if err == nil || !errors.Is(err, buildErr) || !strings.Contains(err.Error(), "cleanup failed") {
		t.Fatalf("err = %v, want the build error joined with the cleanup failure", err)
	}
	if _, statErr := os.Stat(b.session.dir); statErr != nil {
		t.Errorf("the workspace must be kept while something is still mounted in it: %v", statErr)
	}
}

func TestISOBuilderPreprocessUnwindsOnFailure(t *testing.T) {
	r := newISOBuilderRig(t)
	builderResolveFn = func(*config.ImageTemplate, *BaselineInfo, []BaselinePackage) (*ResolutionPlan, error) {
		return nil, errors.New("no such package")
	}
	err := r.b.Preprocess()
	if err == nil || !strings.Contains(err.Error(), "no such package") {
		t.Fatalf("err = %v", err)
	}
	if len(r.b.session.mounted) != 0 {
		t.Errorf("mounts left after a failed Preprocess: %v", r.b.session.mounted)
	}
	if err := r.b.Build(); err == nil {
		t.Error("Build must refuse to run after a failed Preprocess")
	}
}

func TestNewImageBuilderPicksByBaselineFormat(t *testing.T) {
	sandboxDirs(t)
	r := newISOBuilderRig(t)
	b, err := NewImageBuilder(r.b.template)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.(*ISOBuilder); !ok {
		t.Errorf("an ISO baseline got %T", b)
	}
	raw := *r.b.template
	rawBaseline := *raw.Baseline
	rawBaseline.Source = &config.BaselineSource{Path: "/some/base.raw"}
	raw.Baseline = &rawBaseline
	b, err = NewImageBuilder(&raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.(*Builder); !ok {
		t.Errorf("a raw baseline got %T", b)
	}
}
