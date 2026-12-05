package overlay

import (
	"errors"
	"strings"
	"testing"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
)

func TestBuilder_ApplyToHostUsesRunningSystem(t *testing.T) {
	defer saveBuilderSeams().restore()
	r := &builderRecorder{}
	b := installOverlayTestBuilder(t, r)
	b.template.ApplyToHost = true

	var installRoot string
	builderInstallFn = func(_ *BaselineInfo, rootMount string, _ *ResolutionPlan, _ *PreflightReport) (*InstallResult, error) {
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

func TestViolatedRule_AllowKernelUpgrade(t *testing.T) {
	upgradeOK := config.OverlayPolicy{AllowUpgrade: true, AllowKernelUpgrade: true, AllowDowngrade: true}
	tests := []struct {
		name      string
		action    ActionType
		policy    config.OverlayPolicy
		wantRule  string
		wantBlock bool
	}{
		{name: "upgrade blocked without opt-in", action: ActionUpgrade,
			policy: config.OverlayPolicy{AllowUpgrade: true}, wantRule: ruleKernelImmutable, wantBlock: true},
		{name: "upgrade allowed with opt-in", action: ActionUpgrade, policy: upgradeOK},
		{name: "opt-in still needs additive-and-upgrade", action: ActionUpgrade,
			policy: config.OverlayPolicy{AllowKernelUpgrade: true}, wantRule: ruleAllowUpgrade, wantBlock: true},
		{name: "downgrade stays blocked", action: ActionDowngrade, policy: upgradeOK,
			wantRule: ruleKernelImmutable, wantBlock: true},
		{name: "removal stays blocked", action: ActionRemove, policy: upgradeOK,
			wantRule: ruleKernelImmutable, wantBlock: true},
		{name: "adding a kernel is always allowed", action: ActionAdd, policy: config.OverlayPolicy{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := PlannedAction{Package: "linux-image-6.18-intel", Type: tt.action, Kernel: true}
			rule, blocked := violatedRule(a, tt.policy)
			if blocked != tt.wantBlock || rule != tt.wantRule {
				t.Errorf("violatedRule() = (%q, %v), want (%q, %v)", rule, blocked, tt.wantRule, tt.wantBlock)
			}
		})
	}
}

func TestPreflight_AllowKernelUpgradeRequiresGRUB2(t *testing.T) {
	info := &BaselineInfo{OS: "ubuntu", PackageManager: PackageManagerAPT, Bootloader: "systemd-boot"}
	policy := &config.OverlayPolicy{AllowUpgrade: true, AllowKernelUpgrade: true}
	if _, err := Preflight(info, nil, &ResolutionPlan{}, policy); err == nil ||
		!strings.Contains(err.Error(), "allowKernelUpgrade") {
		t.Fatalf("Preflight error = %v, want a GRUB2-only allowKernelUpgrade error", err)
	}
}
