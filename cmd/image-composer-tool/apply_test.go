package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
	"github.com/open-edge-platform/image-composer-tool/internal/provider"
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

// runApplyCmd runs `apply` with the given args against the fake provider, as
// root unless asRoot is false, on a machine marked as a target when marked is true.
func runApplyCmd(t *testing.T, f *applyFakeProvider, asRoot, marked bool, args ...string) (string, error) {
	t.Helper()
	origProvider, origEuid, origMarker := initProvider, applyGeteuid, applyTargetMarker
	applyTargetMarker = filepath.Join(t.TempDir(), "ict-target")
	if marked {
		if err := os.WriteFile(applyTargetMarker, nil, 0o644); err != nil {
			t.Fatalf("creating marker: %v", err)
		}
	}
	initProvider = func(string, string, string) (provider.Provider, error) { return f, nil }
	applyGeteuid = func() int {
		if asRoot {
			return 0
		}
		return 1000
	}
	t.Cleanup(func() {
		initProvider, applyGeteuid, applyTargetMarker = origProvider, origEuid, origMarker
		applyDryRun = false
	})

	cmd := createApplyCommand()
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
		marked    bool
		flags     []string
		wantErr   string // substring; empty means success
		wantPhase [3]bool
		wantOut   string
	}{
		{name: "applies on a marked target", overlay: true, asRoot: true, marked: true,
			wantPhase: [3]bool{true, true, true}, wantOut: "Apply complete"},
		{name: "refuses an unmarked machine", overlay: true, asRoot: true, marked: false,
			wantErr: "not marked as an ICT target"},
		{name: "dry run allowed on an unmarked machine", overlay: true, asRoot: true, marked: false,
			flags: []string{"--dry-run"}, wantPhase: [3]bool{true, false, true}, wantOut: "no changes were made"},
		{name: "requires root", overlay: true, asRoot: false, marked: true, wantErr: "must be run as root"},
		{name: "requires overlay template", overlay: false, asRoot: true, marked: true,
			wantErr: "requires an overlay-mode template"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl := createModeTestTemplate(t)
			if tt.overlay {
				tmpl = createOverlayTestTemplate(t, "ubuntu", "ubuntu24", "x86_64")
			}
			f := &applyFakeProvider{}
			out, err := runApplyCmd(t, f, tt.asRoot, tt.marked, append(tt.flags, tmpl)...)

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
	if _, err := runApplyCmd(t, f, true, false, "--dry-run", createOverlayTestTemplate(t, "ubuntu", "ubuntu24", "x86_64")); err != nil {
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

	tmpl := createOverlayTestTemplate(t, "ubuntu", "ubuntu24", "x86_64")
	failing := &failingPreProvider{applyFakeProvider: f}
	origEuid, origMarker := applyGeteuid, applyTargetMarker
	applyGeteuid = func() int { return 0 }
	applyTargetMarker = filepath.Join(t.TempDir(), "ict-target")
	if err := os.WriteFile(applyTargetMarker, nil, 0o644); err != nil {
		t.Fatalf("creating marker: %v", err)
	}
	initProvider = func(string, string, string) (provider.Provider, error) { return failing, nil }
	t.Cleanup(func() { applyGeteuid, applyTargetMarker = origEuid, origMarker })

	cmd := createApplyCommand()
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
