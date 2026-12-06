package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
	"github.com/open-edge-platform/image-composer-tool/internal/provider"
	"github.com/spf13/cobra"
)

// applyFakeProvider is an overlay-capable fake that also records whether the
// template it was handed was marked ApplyToHost.
type applyFakeProvider struct {
	gateFakeProvider
	sawApplyToHost bool
}

func (f *applyFakeProvider) SupportsOverlay(string, string) bool { return true }

func (f *applyFakeProvider) PreProcess(t *config.ImageTemplate) error {
	f.sawApplyToHost = t.ApplyToHost
	return f.gateFakeProvider.PreProcess(t)
}

// isolateApplyGlobals points the global directories at temporary ones, so apply
// does not create ./tmp in the repository or touch its ownership.
func isolateApplyGlobals(t *testing.T) {
	t.Helper()
	restore, _ := pointGlobalConfigAtRepo(t)
	t.Cleanup(restore)
}

// runApplyCmd runs `apply` with the given args against the fake provider, as
// root unless asRoot is false, with the global directories isolated.
func runApplyCmd(t *testing.T, f *applyFakeProvider, asRoot bool, args ...string) (string, error) {
	t.Helper()
	isolateApplyGlobals(t)
	return execApplyCmd(t, f, asRoot, args...)
}

// newApplyCommand returns the apply command with the current global configuration
// pinned: an initConfig that an earlier test registered on cobra runs before the
// pre-run hook and would reload the configuration over the isolated directories,
// so the hook, which runs after it, puts the snapshot back.
func newApplyCommand() *cobra.Command {
	snapshot := *config.Global()
	cmd := createApplyCommand()
	cmd.PersistentPreRunE = func(*cobra.Command, []string) error {
		restored := snapshot
		config.SetGlobal(&restored)
		return nil
	}
	return cmd
}

// execApplyCmd is runApplyCmd without isolating the global directories, for
// tests that set them up themselves.
func execApplyCmd(t *testing.T, f *applyFakeProvider, asRoot bool, args ...string) (string, error) {
	t.Helper()
	origProvider, origEuid := initProvider, applyGeteuid
	initProvider = func(string, string, string) (provider.Provider, error) { return f, nil }
	applyGeteuid = func() int {
		if asRoot {
			return 0
		}
		return 1000
	}
	t.Cleanup(func() {
		initProvider, applyGeteuid = origProvider, origEuid
		applyDryRun, applyCleanCache = false, false
	})

	cmd := newApplyCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestApply(t *testing.T) {
	tests := []struct {
		name      string
		overlay   bool
		asRoot    bool
		flags     []string
		wantErr   string // substring; empty means success
		wantPhase [3]bool
		wantOut   string
	}{
		{name: "applies", overlay: true, asRoot: true,
			wantPhase: [3]bool{true, true, true}, wantOut: "Apply complete"},
		{name: "dry run stops after pre-processing", overlay: true, asRoot: true,
			flags: []string{"--dry-run"}, wantPhase: [3]bool{true, false, true}, wantOut: "nothing was installed or changed"},
		{name: "requires root", overlay: true, asRoot: false, wantErr: "must be run as root"},
		{name: "requires overlay template", overlay: false, asRoot: true,
			wantErr: "requires an overlay-mode template"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl := createModeTestTemplate(t)
			if tt.overlay {
				tmpl = createOverlayTestTemplate(t, "ubuntu", "ubuntu24", "x86_64")
			}
			f := &applyFakeProvider{}
			out, err := runApplyCmd(t, f, tt.asRoot, append(tt.flags, tmpl)...)

			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
				}
				if f.preEntered {
					t.Error("provider must not run when apply is refused")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got := [3]bool{f.preEntered, f.buildEntered, f.postEntered}
			if got != tt.wantPhase {
				t.Errorf("pre/build/post entered = %v, want %v", got, tt.wantPhase)
			}
			if !f.sawApplyToHost {
				t.Error("provider did not receive a template marked ApplyToHost")
			}
			if !strings.Contains(out, tt.wantOut) {
				t.Errorf("output %q does not contain %q", out, tt.wantOut)
			}
		})
	}
}

func TestApply_DryRunPassesSentinelToPostProcess(t *testing.T) {
	f := &applyFakeProvider{}
	tmpl := createOverlayTestTemplate(t, "ubuntu", "ubuntu24", "x86_64")
	if _, err := runApplyCmd(t, f, true, "--dry-run", tmpl); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !errors.Is(f.postBuildErr, errApplyDryRun) {
		t.Errorf("PostProcess buildErr = %v, want errApplyDryRun so nothing is finalized", f.postBuildErr)
	}
}

func TestApply_PreProcessFailureStillRunsPostProcess(t *testing.T) {
	f := &applyFakeProvider{}
	f.postResult = func(error) error { return nil }
	orig := initProvider
	t.Cleanup(func() { initProvider = orig })
	isolateApplyGlobals(t)

	tmpl := createOverlayTestTemplate(t, "ubuntu", "ubuntu24", "x86_64")
	failing := &failingPreProvider{applyFakeProvider: f}
	origEuid := applyGeteuid
	applyGeteuid = func() int { return 0 }
	initProvider = func(string, string, string) (provider.Provider, error) { return failing, nil }
	t.Cleanup(func() { applyGeteuid = origEuid })

	cmd := newApplyCommand()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{tmpl})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "pre-processing failed") {
		t.Fatalf("error = %v, want pre-processing failure", err)
	}
	if f.buildEntered || !f.postEntered {
		t.Errorf("build/post entered = %v/%v, want false/true", f.buildEntered, f.postEntered)
	}
}

// A signal-cancelled apply still runs PostProcess (under a detached ctx) and
// surfaces context.Canceled so main maps it to exit code 130.
func TestApply_CancelledRunsPostProcessAndReturnsCanceled(t *testing.T) {
	f := &applyFakeProvider{}
	f.postResult = func(error) error { return nil }
	origProvider, origEuid := initProvider, applyGeteuid
	t.Cleanup(func() { initProvider, applyGeteuid = origProvider, origEuid })
	isolateApplyGlobals(t)
	initProvider = func(string, string, string) (provider.Provider, error) { return f, nil }
	applyGeteuid = func() int { return 0 }

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cmd := newApplyCommand()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{createOverlayTestTemplate(t, "ubuntu", "ubuntu24", "x86_64")})
	err := cmd.ExecuteContext(ctx)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "apply cancelled") {
		t.Fatalf("error = %v, want apply cancelled wrapping context.Canceled", err)
	}
	if !f.postEntered {
		t.Error("PostProcess was not run after cancellation")
	}
	if f.buildEntered {
		t.Error("BuildImage ran although the context was already cancelled")
	}
}

// createModeTestTemplate writes a minimal valid create-mode (non-overlay) template.
func createModeTestTemplate(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "create.yml")
	content := "image:\n  name: create-test\n  version: \"1.0.0\"\n" +
		"target:\n  os: ubuntu\n  dist: ubuntu24\n  arch: x86_64\n  imageType: raw\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing template: %v", err)
	}
	return path
}

// failingPreProvider fails PreProcess so the cleanup path can be checked.
type failingPreProvider struct{ *applyFakeProvider }

func (f *failingPreProvider) PreProcess(*config.ImageTemplate) error {
	return errors.New("resolve failed")
}

// apply refuses a kernel swap on the running system, before touching anything.
func TestApply_RejectsReplaceKernel(t *testing.T) {
	tmpl := createOverlayTestTemplate(t, "ubuntu", "ubuntu24", "x86_64")
	policy := "\noverlayPolicy:\n  packageOperation: additive-and-upgrade\n" +
		"  replaceKernel:\n    package: linux-image-generic\n"
	f, err := os.OpenFile(tmpl, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("opening template: %v", err)
	}
	if _, err := f.WriteString(policy); err != nil {
		t.Fatalf("writing template: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("closing template: %v", err)
	}

	p := &applyFakeProvider{}
	_, err = runApplyCmd(t, p, true, "--dry-run", tmpl)
	if err == nil || !strings.Contains(err.Error(), "replaceKernel") {
		t.Fatalf("error = %v, want replaceKernel rejected", err)
	}
	if p.preEntered {
		t.Error("PreProcess ran; apply must reject replaceKernel first")
	}
}

// TestApply_CleanCacheRemovesDownloadedPackages checks that --clean-cache empties
// the package cache before the pipeline runs, and that without it the cache is kept.
func TestApply_CleanCacheRemovesDownloadedPackages(t *testing.T) {
	for _, clean := range []bool{false, true} {
		t.Run(fmt.Sprintf("clean-cache=%v", clean), func(t *testing.T) {
			restore, cacheDir, _ := configureTempGlobalCLI(t)
			defer restore()
			cached := filepath.Join(cacheDir, "pkgCache", "ubuntu-ubuntu24-amd64", "overlay", "bash_5.2_amd64.deb")
			if err := os.MkdirAll(filepath.Dir(cached), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cached, []byte("deb"), 0o644); err != nil {
				t.Fatal(err)
			}
			args := []string{"--dry-run", createOverlayTestTemplate(t, "ubuntu", "ubuntu24", "x86_64")}
			if clean {
				args = append([]string{"--clean-cache"}, args...)
			}
			if _, err := execApplyCmd(t, &applyFakeProvider{}, true, args...); err != nil {
				t.Fatalf("apply: %v", err)
			}
			_, err := os.Stat(cached)
			if gone := os.IsNotExist(err); gone != clean {
				t.Errorf("cached package removed = %v, want %v (stat err %v)", gone, clean, err)
			}
		})
	}
}
