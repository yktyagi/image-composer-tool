package overlay

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/runctx"
)

func TestBuilder_ApplyToHostUsesRunningSystem(t *testing.T) {
	defer saveBuilderSeams().restore()
	r := &builderRecorder{}
	b := installOverlayTestBuilder(t, r)
	b.template.ApplyToHost = true

	var installRoot string
	builderInstallFn = func(_ *BaselineInfo, rootMount string, _ *ResolutionPlan,
		_ *PreflightReport) (*InstallResult, error) {
		r.note("install")
		installRoot = rootMount
		return &InstallResult{Installed: []string{"curl"}}, nil
	}

	if err := b.Preprocess(); err != nil {
		t.Fatalf("Preprocess: %v", err)
	}
	if err := b.Build(); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if err := b.Postprocess(nil); err != nil {
		t.Fatalf("Postprocess: %v", err)
	}

	// No image is acquired, mounted, resized, emitted or converted; the SBOM is
	// still embedded into the running system.
	want := []string{"detect", "validateUsers", "resolve", "preflight", "packagePlan", "install", "users",
		"configure", "addFiles:pre-initramfs", "regenBoot", "grubRegen", "addFiles", "sbom"}
	if !equalStrings(r.calls, want) {
		t.Errorf("stage order = %v, want %v", r.calls, want)
	}
	if installRoot != "/" {
		t.Errorf("install root = %q, want %q", installRoot, "/")
	}
	if r.teardowns != 0 || r.detaches != 0 || r.removeCopies != 0 {
		t.Errorf("teardown/detach/removeCopy = %d/%d/%d, want 0/0/0", r.teardowns, r.detaches, r.removeCopies)
	}
}

func TestBuilder_ApplyToHostFailureReleasesNothing(t *testing.T) {
	defer saveBuilderSeams().restore()
	r := &builderRecorder{installErr: errors.New("dpkg failed")}
	b := installOverlayTestBuilder(t, r)
	b.template.ApplyToHost = true

	if err := b.Preprocess(); err != nil {
		t.Fatalf("Preprocess: %v", err)
	}
	buildErr := b.Build()
	if buildErr == nil {
		t.Fatal("Build: want install error, got nil")
	}
	if err := b.Postprocess(buildErr); err != nil {
		t.Fatalf("Postprocess: %v", err)
	}
	if r.teardowns != 0 || r.detaches != 0 || r.removeCopies != 0 {
		t.Errorf("teardown/detach/removeCopy = %d/%d/%d, want 0/0/0", r.teardowns, r.detaches, r.removeCopies)
	}
}

func TestSkipOnHostRoot(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		root     string
		wantCall bool
	}{
		{name: "host root", root: "/", wantCall: false},
		{name: "host root unclean", root: "//", wantCall: false},
		{name: "mounted baseline", root: "/wd/mnt/root", wantCall: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			called := false
			fn := skipOnHostRoot(func(string) error { called = true; return nil })
			if err := fn(tt.root); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if called != tt.wantCall {
				t.Errorf("wrapped fn called = %v, want %v", called, tt.wantCall)
			}
		})
	}
}

// A re-run of apply must not fail on accounts an earlier apply created: they are
// left unchanged and only the missing users remain to be created.
func TestValidateOverlayUsers_ApplyToHostSkipsExistingUsers(t *testing.T) {
	stubHostAccounts(t)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	passwd := "root:x:0:0:root:/root:/bin/bash\nedge:x:1000:1000::/home/edge:/bin/bash\n"
	if err := os.WriteFile(filepath.Join(root, "etc", "passwd"), []byte(passwd), 0o644); err != nil {
		t.Fatal(err)
	}
	newTemplate := func(applyToHost bool) *config.ImageTemplate {
		tmpl := &config.ImageTemplate{ApplyToHost: applyToHost}
		tmpl.SystemConfig.Users = []config.UserConfig{{Name: "edge"}, {Name: "lab"}}
		return tmpl
	}

	if err := ValidateOverlayUsers(newTemplate(false), root); err == nil {
		t.Fatal("build mode: want an existing-user conflict, got nil")
	}
	tmpl := newTemplate(true)
	if err := ValidateOverlayUsers(tmpl, root); err != nil {
		t.Fatalf("apply mode: unexpected error: %v", err)
	}
	if got := tmpl.GetUsers(); len(got) != 1 || got[0].Name != "lab" {
		t.Errorf("users left to create = %+v, want only lab", got)
	}
}

func TestBaselineExternalSBOMPath_IgnoredOnApply(t *testing.T) {
	tmpl := &config.ImageTemplate{
		ApplyToHost: true,
		Baseline:    &config.Baseline{Source: &config.BaselineSource{SBOMPath: "/data/base.spdx.json"}},
	}
	if got := baselineExternalSBOMPath(tmpl); got != "" {
		t.Errorf("baselineExternalSBOMPath = %q, want empty for apply", got)
	}
}

// On the running system every absolute destination is under "/", so only a path
// that climbs above the root is rejected — the same paths build rejects.
func TestSafeChrootDest_HostRoot(t *testing.T) {
	t.Parallel()
	tests := []struct {
		rel     string
		want    string
		wantErr bool
	}{
		{rel: "/etc/ict/app.conf", want: "/etc/ict/app.conf"},
		{rel: "etc/hosts", want: "/etc/hosts"},
		{rel: "/etc/a/../b", want: "/etc/b"},
		{rel: "../../etc/passwd", wantErr: true},
		{rel: "/etc/../../x", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.rel, func(t *testing.T) {
			t.Parallel()
			got, err := safeChrootDest("/", tt.rel)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Errorf("safeChrootDest(\"/\", %q) = (%q, %v), want (%q, error %v)", tt.rel, got, err, tt.want, tt.wantErr)
			}
		})
	}
}

// After a signal the install teardown's unmounts fail under the cancelled
// context; the mounts stay registered so the signal backstop unmounts them.
// A clean teardown unregisters them.
func TestMountChrootForInstall_RegistersWithCoordinator(t *testing.T) {
	for _, failFirst := range []bool{false, true} {
		origBind, origUmount := bindMountArtifacts, umountArtifacts
		t.Cleanup(func() { bindMountArtifacts, umountArtifacts = origBind, origUmount })
		stubSysfsMounts(t)
		bindMountArtifacts = func(string, string, string) error { return nil }
		umounts := 0
		umountArtifacts = func(string) error {
			umounts++
			if failFirst && umounts == 1 {
				return context.Canceled
			}
			return nil
		}
		coord := runctx.New()
		runctx.Set(coord)
		t.Cleanup(runctx.Clear)

		teardown, err := mountChrootForInstall("/wd/mnt/root", "/wd/cache/overlay")
		if err != nil {
			t.Fatalf("mountChrootForInstall: %v", err)
		}
		var terr error
		teardown(&terr)
		if want := map[bool]int{false: 0, true: 1}[failFirst]; coord.Len() != want {
			t.Errorf("failFirst=%v: %d cleanup(s) registered after teardown, want %d", failFirst, coord.Len(), want)
		}
		if residual := coord.Run(context.Background()); len(residual) != 0 {
			t.Errorf("failFirst=%v: backstop left %v", failFirst, residual)
		}
		if want := map[bool]int{false: 1, true: 2}[failFirst]; umounts != want {
			t.Errorf("failFirst=%v: artifact cache unmounted %d time(s), want %d", failFirst, umounts, want)
		}
	}
}

// A setup that fails part way is rolled back, and the mounts stay registered for
// the signal backstop unless the rollback worked: the registration comes first, so
// even a rollback that fails leaves them covered.
func TestMountChrootForInstall_PartialSetupStaysRegisteredUnlessRolledBack(t *testing.T) {
	for _, rollbackFails := range []bool{false, true} {
		origBind, origUmount := bindMountArtifacts, umountArtifacts
		t.Cleanup(func() { bindMountArtifacts, umountArtifacts = origBind, origUmount })
		stubSysfsMounts(t)
		bindMountArtifacts = func(string, string, string) error { return errors.New("bind failed") }
		umountArtifacts = func(string) error {
			if rollbackFails {
				return errors.New("busy")
			}
			return nil
		}
		coord := runctx.New()
		runctx.Set(coord)
		t.Cleanup(runctx.Clear)

		if _, err := mountChrootForInstall("/wd/mnt/root", "/wd/cache/overlay"); err == nil {
			t.Fatalf("rollbackFails=%v: want the bind failure", rollbackFails)
		}
		if want := map[bool]int{false: 0, true: 1}[rollbackFails]; coord.Len() != want {
			t.Errorf("rollbackFails=%v: %d cleanup(s) registered, want %d", rollbackFails, coord.Len(), want)
		}
	}
}

// After a signal the teardown unmounts under a fresh context, not the cancelled
// one, so the mounts are released in order before PostProcess unmounts the root.
func TestMountChrootForInstall_TeardownAfterCancel(t *testing.T) {
	origBind, origUmount := bindMountArtifacts, umountArtifacts
	t.Cleanup(func() { bindMountArtifacts, umountArtifacts = origBind, origUmount })
	stubSysfsMounts(t)
	bindMountArtifacts = func(string, string, string) error { return nil }
	var ctxErr error
	umountArtifacts = func(string) error { ctxErr = runctx.Context().Err(); return ctxErr }

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	t.Cleanup(runctx.SetContext(ctx))

	teardown, err := mountChrootForInstall("/wd/mnt/root", "/wd/cache/overlay")
	if err != nil {
		t.Fatalf("mountChrootForInstall: %v", err)
	}
	var terr error
	teardown(&terr)
	if ctxErr != nil || terr != nil {
		t.Errorf("unmount ran under a cancelled context (%v); teardown error %v", ctxErr, terr)
	}
}

// On the running system the artifacts are read in place: nothing is mounted at
// /run/overlay-pkgs, so a directory already there is never unmounted or deleted.
func TestInstallOverlayPackages_HostRootReadsArtifactsInPlace(t *testing.T) {
	dir := writeArtifacts(t, t.TempDir(), "curl_8.deb")
	plan := &ResolutionPlan{
		Requested:   []string{"curl"},
		DownloadDir: dir,
		ToInstall:   []ResolvedPackage{{Name: "curl", Version: "8", Arch: "amd64", URL: "https://r/curl_8.deb"}},
	}
	backend := &fakeInstaller{fam: PackageManagerAPT}
	h := &installHarness{}
	var err error
	withStubbedInstall(t, backend, h, func() {
		_, err = InstallOverlayPackages(aptInfo(), "/", plan, passedReport())
	})
	if err != nil {
		t.Fatalf("InstallOverlayPackages: %v", err)
	}
	if backend.gotReq.artifactChrootDir != dir {
		t.Errorf("artifactChrootDir = %q, want the artifact cache %q", backend.gotReq.artifactChrootDir, dir)
	}
	if len(h.bindMounts) != 0 || len(h.umountedBinds) != 0 {
		t.Errorf("bind mounts/unmounts = %v/%v, want none on the running system", h.bindMounts, h.umountedBinds)
	}
}

// apply writes the system's SBOM only when it can merge into an existing one; a
// delta-only document must not be published as the machine's inventory.
func TestGenerateOverlaySBOM_ApplyToHostNeedsBaseSBOM(t *testing.T) {
	withOverlaySBOMTempDir(t)
	orig := copySBOMToChrootFn
	t.Cleanup(func() { copySBOMToChrootFn = orig })
	copied := false
	copySBOMToChrootFn = func(string) error { copied = true; return nil }

	plan := &ResolutionPlan{ToInstall: []ResolvedPackage{{Name: "tree", Version: "2.1.1", Type: "deb"}}}
	for _, applyToHost := range []bool{false, true} {
		copied = false
		tmpl := &config.ImageTemplate{ApplyToHost: applyToHost}
		if _, err := generateOverlaySBOM(tmpl, &BaselineInfo{PackageType: "deb"}, t.TempDir(), plan, nil); err != nil {
			t.Fatalf("applyToHost=%v: generateOverlaySBOM: %v", applyToHost, err)
		}
		if copied == applyToHost {
			t.Errorf("applyToHost=%v: SBOM written = %v, want %v", applyToHost, copied, !applyToHost)
		}
	}
}

// pendingInstaller is a fakeInstaller that also reports packages the system has
// not finished configuring.
type pendingInstaller struct {
	*fakeInstaller
	pending string
	checked []string
}

func (p *pendingInstaller) rejectPendingConfiguration(rootMount string) error {
	p.checked = append(p.checked, rootMount)
	if p.pending != "" {
		return errors.New(p.pending)
	}
	return nil
}

func TestInstallOverlayPackages_PendingConfigurationOnHostRoot(t *testing.T) {
	tests := []struct {
		name        string
		root        string
		pending     string
		wantErr     bool
		wantChecked int
	}{
		{name: "running system with unfinished packages", root: "/", pending: "unconfigured", wantErr: true, wantChecked: 1},
		{name: "running system, nothing pending", root: "/", wantChecked: 1},
		{name: "mounted baseline is not checked", root: "/mnt/root", pending: "unconfigured"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := writeArtifacts(t, t.TempDir(), "curl_8.deb")
			plan := &ResolutionPlan{
				Requested:   []string{"curl"},
				DownloadDir: dir,
				ToInstall:   []ResolvedPackage{{Name: "curl", Version: "8", Arch: "amd64", URL: "https://r/curl_8.deb"}},
			}
			backend := &pendingInstaller{fakeInstaller: &fakeInstaller{fam: PackageManagerAPT}, pending: tt.pending}
			var err error
			withStubbedInstall(t, backend, &installHarness{}, func() {
				_, err = InstallOverlayPackages(aptInfo(), tt.root, plan, passedReport())
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if len(backend.checked) != tt.wantChecked {
				t.Errorf("pending-configuration checks = %v, want %d", backend.checked, tt.wantChecked)
			}
			if tt.wantErr && (backend.installCalls != 0 || backend.removeCalls != 0) {
				t.Errorf("installs/removals = %d/%d, want none after the rejection", backend.installCalls, backend.removeCalls)
			}
		})
	}
}

func TestDebRejectPendingConfiguration(t *testing.T) {
	tests := []struct {
		name    string
		out     string
		err     error
		wantErr string
	}{
		{name: "clean", out: ""},
		{name: "unconfigured packages", out: "The following packages have been unpacked but not yet configured:\n foo\n",
			wantErr: "not finished installing"},
		{name: "audit cannot run", out: "bash: dpkg: command not found", err: errors.New("exit status 127"),
			wantErr: "checking for unfinished"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := &stubExecutor{out: tt.out, err: tt.err}
			stubShell(t, stub)
			err := (&debInstallerBackend{}).rejectPendingConfiguration("/")
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			if stub.cmd != "dpkg --audit" || stub.chroot != "/" {
				t.Errorf("ran %q in %q, want dpkg --audit in /", stub.cmd, stub.chroot)
			}
			if tt.wantErr == "not finished installing" && !strings.Contains(err.Error(), "foo") {
				t.Errorf("error should show dpkg's list of packages: %v", err)
			}
			if tt.err != nil && strings.Contains(err.Error(), "dpkg --configure") {
				t.Errorf("a failed audit must not advise finishing packages: %v", err)
			}
		})
	}
}
