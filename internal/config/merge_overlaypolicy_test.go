package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestMergeOverlayPolicy(t *testing.T) {
	common := &OverlayPolicy{PackageOperation: "additive-and-upgrade", ConflictPolicy: "fail"}
	tests := []struct {
		name   string
		parent *OverlayPolicy
		child  *OverlayPolicy
		want   *OverlayPolicy
	}{
		{name: "no child keeps parent", parent: common, child: nil, want: common},
		{name: "no parent takes child", parent: nil, child: common, want: common},
		{
			name:   "child adds kernel settings and inherits the rest",
			parent: common,
			child:  &OverlayPolicy{KernelCmdline: "console=ttyS0", GrubDefault: "Advanced options for Ubuntu>X"},
			want: &OverlayPolicy{PackageOperation: "additive-and-upgrade", ConflictPolicy: "fail",
				KernelCmdline: "console=ttyS0", GrubDefault: "Advanced options for Ubuntu>X"},
		},
		{
			name:   "child overrides strings and replaceKernel",
			parent: &OverlayPolicy{PackageOperation: "additive-only", ReplaceKernel: &ReplaceKernel{Package: "a"}},
			child:  &OverlayPolicy{PackageOperation: "additive-and-upgrade", ReplaceKernel: &ReplaceKernel{Package: "b"}},
			want:   &OverlayPolicy{PackageOperation: "additive-and-upgrade", ReplaceKernel: &ReplaceKernel{Package: "b"}},
		},
		{
			name:   "unset child opt-ins are inherited",
			parent: &OverlayPolicy{AllowDowngrade: true, allowDowngradeSet: true, AllowKernelUpgrade: true, allowKernelUpgradeSet: true},
			child:  &OverlayPolicy{KernelCmdline: "quiet"},
			want: &OverlayPolicy{AllowDowngrade: true, allowDowngradeSet: true, AllowKernelUpgrade: true,
				allowKernelUpgradeSet: true, KernelCmdline: "quiet"},
		},
		{
			name:   "child that sets an opt-in to false switches it off",
			parent: &OverlayPolicy{AllowPackageRemoval: true, allowPackageRemovalSet: true},
			child:  &OverlayPolicy{AllowPackageRemoval: false, allowPackageRemovalSet: true},
			want:   &OverlayPolicy{AllowPackageRemoval: false, allowPackageRemovalSet: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := mergeOverlayPolicy(tt.parent, tt.child); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("mergeOverlayPolicy() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// A per-platform overlay template that extends a common one inherits the common
// packages, configurations and overlayPolicy, adding only its own kernel settings.
func TestLoadAndMergeTemplate_OverlayPlatformExtendsCommon(t *testing.T) {
	dir := t.TempDir()
	common := `image:
  name: bkc-common
  version: "1.0"
target:
  os: ubuntu
  dist: ubuntu24
  arch: x86_64
  imageType: raw
baseline:
  mode: overlay
  source:
    path: /path/to/baseline.raw
    format: raw
overlayPolicy:
  packageOperation: additive-and-upgrade
  conflictPolicy: fail
  allowDowngrade: true
  allowKernelUpgrade: true
systemConfig:
  name: bkc-common
  packages:
    - curl
  configurations:
    - cmd: "echo common"
`
	platform := `extends: common.yml
image:
  name: bkc-mtl
  version: "1.0"
target:
  os: ubuntu
  dist: ubuntu24
  arch: x86_64
  imageType: raw
overlayPolicy:
  kernelCmdline: "console=ttyS0"
systemConfig:
  name: bkc-mtl
  packages:
    - vainfo
  configurations:
    - cmd: "echo mtl"
`
	for name, content := range map[string]string{"common.yml": common, "mtl.yml": platform} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}

	got, err := LoadAndMergeTemplate(filepath.Join(dir, "mtl.yml"))
	if err != nil {
		t.Fatalf("LoadAndMergeTemplate: %v", err)
	}
	if !got.IsOverlayMode() {
		t.Fatal("platform template must inherit overlay mode from common")
	}
	p := got.OverlayPolicy
	if p == nil || p.PackageOperation != "additive-and-upgrade" || p.ConflictPolicy != "fail" ||
		p.KernelCmdline != "console=ttyS0" || !p.AllowUpgrade || !p.AllowDowngrade || !p.AllowKernelUpgrade {
		t.Errorf("overlayPolicy = %+v, want common policy plus platform kernelCmdline", p)
	}
	if want := []string{"curl", "vainfo"}; !reflect.DeepEqual(got.SystemConfig.Packages, want) {
		t.Errorf("packages = %v, want %v", got.SystemConfig.Packages, want)
	}
	var cmds []string
	for _, c := range got.SystemConfig.Configurations {
		cmds = append(cmds, c.Cmd)
	}
	if want := []string{"echo common", "echo mtl"}; !reflect.DeepEqual(cmds, want) {
		t.Errorf("configurations = %v, want %v", cmds, want)
	}
}

// Deferring the per-layer overlayPolicy check for an `extends` child must not let
// overlayPolicy into a chain that never declares overlay mode.
func TestLoadAndMergeTemplate_OverlayPolicyRejectedInCreateChain(t *testing.T) {
	dir := t.TempDir()
	parent := "image:\n  name: p\n  version: \"1.0\"\n" +
		"target:\n  os: ubuntu\n  dist: ubuntu24\n  arch: x86_64\n  imageType: raw\n"
	child := "extends: parent.yml\n" + parent + "overlayPolicy:\n  kernelCmdline: \"console=ttyS0\"\n"
	for name, content := range map[string]string{"parent.yml": parent, "child.yml": child} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}
	if _, err := LoadAndMergeTemplate(filepath.Join(dir, "child.yml")); err == nil {
		t.Fatal("want overlayPolicy rejected for a create-mode chain, got nil error")
	}
}
