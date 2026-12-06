package overlay

import (
	"strings"
	"testing"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
)

func TestViolatedRule_AllowKernelUpgrade(t *testing.T) {
	t.Parallel()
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
			t.Parallel()
			a := PlannedAction{Package: "linux-image-6.18-intel", Type: tt.action, Kernel: true}
			rule, blocked := violatedRule(a, tt.policy)
			if blocked != tt.wantBlock || rule != tt.wantRule {
				t.Errorf("violatedRule() = (%q, %v), want (%q, %v)", rule, blocked, tt.wantRule, tt.wantBlock)
			}
		})
	}
}

// Settings applied by GRUB regeneration are rejected in preflight on a non-GRUB2
// baseline, so a dry run reports them before anything is installed.
func TestPreflight_GRUBSettingsRequireGRUB2(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		policy config.OverlayPolicy
		want   string
	}{
		{name: "allowKernelUpgrade", policy: config.OverlayPolicy{AllowUpgrade: true, AllowKernelUpgrade: true},
			want: "allowKernelUpgrade"},
		{name: "kernelCmdline", policy: config.OverlayPolicy{KernelCmdline: "quiet"}, want: "kernelCmdline"},
		{name: "grubDefault", policy: config.OverlayPolicy{GrubDefault: "0"}, want: "grubDefault"},
		{name: "kernelCmdline and grubDefault", policy: config.OverlayPolicy{KernelCmdline: "quiet", GrubDefault: "0"},
			want: "kernelCmdline and overlayPolicy.grubDefault"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			info := &BaselineInfo{OS: "ubuntu", PackageManager: PackageManagerAPT, Bootloader: "systemd-boot"}
			if _, err := Preflight(info, nil, &ResolutionPlan{}, &tt.policy); err == nil ||
				!strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "grub2") {
				t.Fatalf("Preflight error = %v, want a GRUB2-only %s error", err, tt.want)
			}
		})
	}
}

// An in-place kernel upgrade needs DEB packages: on an RPM baseline rpm -U would
// erase the older kernels.
func TestPreflight_AllowKernelUpgradeRequiresDEB(t *testing.T) {
	t.Parallel()
	info := &BaselineInfo{OS: "azure-linux", PackageManager: PackageManagerDNF, Bootloader: "grub2"}
	policy := config.OverlayPolicy{AllowUpgrade: true, AllowKernelUpgrade: true}
	if _, err := Preflight(info, nil, &ResolutionPlan{}, &policy); err == nil ||
		!strings.Contains(err.Error(), "allowKernelUpgrade") || !strings.Contains(err.Error(), "DEB") {
		t.Fatalf("Preflight error = %v, want a DEB-only allowKernelUpgrade error", err)
	}
}

// GRUB is regenerated for a kernel package the plan actually upgraded, even when
// no new kernel version string appears (a package revision bump), and for any
// removed kernel. The allowKernelUpgrade opt-in alone, with no kernel change in
// the plan, does not regenerate.
func TestRegenerateGrub_KernelUpgradeOrRemoval(t *testing.T) {
	tests := []struct {
		name          string
		report        *PreflightReport
		before, after []string
		wantRegen     bool
	}{
		{name: "kernel package upgraded, same version string",
			report: &PreflightReport{Actions: []PlannedAction{
				{Package: "linux-image-6.18-intel", Type: ActionUpgrade, Kernel: true}}},
			before: []string{"6.18-intel"}, after: []string{"6.18-intel"}, wantRegen: true},
		{name: "a kernel was removed", report: &PreflightReport{},
			before: []string{"6.18.1-intel", "6.18.0-intel"}, after: []string{"6.18.1-intel"}, wantRegen: true},
		{name: "opt-in set but only userspace packages changed",
			report: &PreflightReport{Actions: []PlannedAction{{Package: "curl", Type: ActionUpgrade}}},
			before: []string{"6.18-intel"}, after: []string{"6.18-intel"}, wantRegen: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotCmd := stubGrubRegen(t)
			stubDetectKernels(t, tt.after)
			tmpl := &config.ImageTemplate{OverlayPolicy: &config.OverlayPolicy{
				PackageOperation: "additive-and-upgrade", AllowUpgrade: true, AllowKernelUpgrade: true}}
			info := &BaselineInfo{Bootloader: "grub2", Kernels: tt.before}
			if err := RegenerateGrub(tmpl, info, "/mnt/root", hasKernelUpgrade(tt.report)); err != nil {
				t.Fatalf("RegenerateGrub: %v", err)
			}
			if regen := *gotCmd != ""; regen != tt.wantRegen {
				t.Errorf("GRUB regenerated = %v, want %v", regen, tt.wantRegen)
			}
		})
	}
}
