package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestMergeOverlayPolicy(t *testing.T) {
	t.Parallel()
	common := &OverlayPolicy{PackageOperation: "additive-and-upgrade", ConflictPolicy: "fail"}
	// A merged policy carries the upgrade gate derived from its packageOperation.
	commonMerged := &OverlayPolicy{PackageOperation: "additive-and-upgrade", AllowUpgrade: true, ConflictPolicy: "fail"}
	tests := []struct {
		name   string
		parent *OverlayPolicy
		child  *OverlayPolicy
		want   *OverlayPolicy
	}{
		{name: "no child keeps parent", parent: common, child: nil, want: commonMerged},
		{name: "no parent takes child", parent: nil, child: common, want: commonMerged},
		{
			name:   "child adds kernel settings and inherits the rest",
			parent: common,
			child:  &OverlayPolicy{KernelCmdline: "console=ttyS0", GrubDefault: "Advanced options for Ubuntu>X"},
			want: &OverlayPolicy{PackageOperation: "additive-and-upgrade", AllowUpgrade: true, ConflictPolicy: "fail",
				KernelCmdline: "console=ttyS0", GrubDefault: "Advanced options for Ubuntu>X"},
		},
		{
			name:   "child overrides strings and replaceKernel",
			parent: &OverlayPolicy{PackageOperation: "additive-only", ReplaceKernel: &ReplaceKernel{Package: "a"}},
			child:  &OverlayPolicy{PackageOperation: "additive-and-upgrade", ReplaceKernel: &ReplaceKernel{Package: "b"}},
			want: &OverlayPolicy{PackageOperation: "additive-and-upgrade", AllowUpgrade: true,
				ReplaceKernel: &ReplaceKernel{Package: "b"}},
		},
		{
			name:   "child that goes back to additive-only clears the derived upgrade gate",
			parent: &OverlayPolicy{PackageOperation: "additive-and-upgrade", AllowUpgrade: true},
			child:  &OverlayPolicy{PackageOperation: "additive-only"},
			want:   &OverlayPolicy{PackageOperation: "additive-only"},
		},
		{
			name:   "a child policy without replaceKernel does not inherit the parent's swap",
			parent: &OverlayPolicy{PackageOperation: "additive-and-upgrade", ReplaceKernel: &ReplaceKernel{Package: "a"}},
			child:  &OverlayPolicy{KernelCmdline: "quiet"},
			want:   &OverlayPolicy{PackageOperation: "additive-and-upgrade", AllowUpgrade: true, KernelCmdline: "quiet"},
		},
		{
			name: "unset child opt-ins are inherited",
			parent: &OverlayPolicy{AllowDowngrade: true, allowDowngradeSet: true,
				AllowKernelUpgrade: true, allowKernelUpgradeSet: true},
			child: &OverlayPolicy{KernelCmdline: "quiet"},
			want: &OverlayPolicy{AllowDowngrade: true, allowDowngradeSet: true, AllowKernelUpgrade: true,
				allowKernelUpgradeSet: true, KernelCmdline: "quiet"},
		},
		{
			name:   "child that sets an opt-in to false switches it off",
			parent: &OverlayPolicy{AllowPackageRemoval: true, allowPackageRemovalSet: true},
			child:  &OverlayPolicy{AllowPackageRemoval: false, allowPackageRemovalSet: true},
			want:   &OverlayPolicy{AllowPackageRemoval: false, allowPackageRemovalSet: true},
		},
		{
			// Built in code, so no presence flag is set: true still counts.
			name:   "child built in code with opt-ins set to true",
			parent: common,
			child:  &OverlayPolicy{AllowKernelUpgrade: true, AllowDowngrade: true, AllowPackageRemoval: true},
			want: &OverlayPolicy{PackageOperation: "additive-and-upgrade", AllowUpgrade: true, ConflictPolicy: "fail",
				AllowKernelUpgrade: true, allowKernelUpgradeSet: true, AllowDowngrade: true, allowDowngradeSet: true,
				AllowPackageRemoval: true, allowPackageRemovalSet: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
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
	_, err := LoadAndMergeTemplate(filepath.Join(dir, "child.yml"))
	if err == nil || !strings.Contains(err.Error(), "overlayPolicy must not be set") {
		t.Fatalf("error = %v, want overlayPolicy rejected for a create-mode chain", err)
	}
}

// A child layer may set an opt-in that needs packageOperation
// additive-and-upgrade while inheriting packageOperation from its parent; the
// coupling is enforced on the merged template instead of the layer alone.
func TestLoadAndMergeTemplate_ChildOptInInheritsPackageOperation(t *testing.T) {
	const head = "image:\n  name: t\n  version: \"1.0\"\n" +
		"target:\n  os: ubuntu\n  dist: ubuntu24\n  arch: x86_64\n  imageType: raw\n"
	const baseline = "baseline:\n  mode: overlay\n  source:\n    path: /path/to/baseline.raw\n"
	tests := []struct {
		name     string
		parentOp string
		child    string
		wantErr  bool
	}{
		{name: "opt-in only", parentOp: "additive-and-upgrade",
			child: "overlayPolicy:\n  allowKernelUpgrade: true\n"},
		{name: "opt-in with redeclared baseline", parentOp: "additive-and-upgrade",
			child: baseline + "overlayPolicy:\n  allowKernelUpgrade: true\n"},
		{name: "merged chain without additive-and-upgrade is rejected", parentOp: "additive-only",
			child: baseline + "overlayPolicy:\n  allowKernelUpgrade: true\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			parent := head + baseline + "overlayPolicy:\n  packageOperation: " + tt.parentOp + "\n"
			files := map[string]string{"parent.yml": parent, "child.yml": "extends: parent.yml\n" + head + tt.child}
			for name, content := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatalf("writing %s: %v", name, err)
				}
			}
			got, err := LoadAndMergeTemplate(filepath.Join(dir, "child.yml"))
			if tt.wantErr {
				if err == nil {
					t.Fatal("want error for allowKernelUpgrade without additive-and-upgrade, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadAndMergeTemplate: %v", err)
			}
			if p := got.OverlayPolicy; p == nil || !p.AllowKernelUpgrade || !p.AllowUpgrade {
				t.Errorf("overlayPolicy = %+v, want inherited additive-and-upgrade plus allowKernelUpgrade", p)
			}
		})
	}
}

// An intermediate layer that extends a parent is not judged alone: a layer above
// it can still set packageOperation, so the opt-in coupling is checked on the
// merged template, however the layers redeclare the baseline.
func TestLoadAndMergeTemplate_IntermediateLayerCouplingDeferredToMerge(t *testing.T) {
	const head = "image:\n  name: t\n  version: \"1.0\"\n" +
		"target:\n  os: ubuntu\n  dist: ubuntu24\n  arch: x86_64\n  imageType: raw\n"
	const baseline = "baseline:\n  mode: overlay\n  source:\n    path: /path/to/baseline.raw\n"
	middle := "extends: root.yml\n" + head + baseline +
		"overlayPolicy:\n  packageOperation: additive-only\n  allowKernelUpgrade: true\n"
	tests := []struct {
		name    string
		leaf    string
		wantErr bool
	}{
		{name: "leaf sets additive-and-upgrade", leaf: "overlayPolicy:\n  packageOperation: additive-and-upgrade\n"},
		{name: "leaf leaves additive-only", leaf: "", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			files := map[string]string{
				"root.yml":   head + baseline,
				"middle.yml": middle,
				"leaf.yml":   "extends: middle.yml\n" + head + tt.leaf,
			}
			for name, content := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatalf("writing %s: %v", name, err)
				}
			}
			got, err := LoadAndMergeTemplate(filepath.Join(dir, "leaf.yml"))
			if tt.wantErr {
				if err == nil {
					t.Fatal("want the merged additive-only policy with allowKernelUpgrade rejected, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadAndMergeTemplate: %v", err)
			}
			if p := got.OverlayPolicy; p == nil || !p.AllowKernelUpgrade || !p.AllowUpgrade {
				t.Errorf("overlayPolicy = %+v, want additive-and-upgrade plus allowKernelUpgrade", p)
			}
		})
	}
}

// The merge returns a copy, so the caller's policies are never aliased.
func TestMergeOverlayPolicy_ReturnsCopy(t *testing.T) {
	t.Parallel()
	p := &OverlayPolicy{PackageOperation: "additive-and-upgrade"}
	for _, got := range []*OverlayPolicy{mergeOverlayPolicy(p, nil), mergeOverlayPolicy(nil, p)} {
		if got == p {
			t.Fatal("mergeOverlayPolicy returned its input pointer")
		}
	}
	if mergeOverlayPolicy(nil, nil) != nil {
		t.Error("mergeOverlayPolicy(nil, nil) != nil")
	}
}

// replaceKernel and its package slice are copied too, so changing the merged
// policy never changes the layer it was built from.
func TestMergeOverlayPolicy_ReplaceKernelNotAliased(t *testing.T) {
	t.Parallel()
	layer := &OverlayPolicy{ReplaceKernel: &ReplaceKernel{Package: "linux-image-a", AdditionalPackages: []string{"linux-headers-a"}}}
	for name, got := range map[string]*OverlayPolicy{
		"child with parent": mergeOverlayPolicy(&OverlayPolicy{}, layer),
		"child only":        mergeOverlayPolicy(nil, layer),
		"parent only":       mergeOverlayPolicy(layer, nil),
	} {
		if got.ReplaceKernel == layer.ReplaceKernel {
			t.Errorf("%s: ReplaceKernel pointer is shared with the layer", name)
		}
		got.ReplaceKernel.AdditionalPackages[0] = "changed"
		if layer.ReplaceKernel.AdditionalPackages[0] != "linux-headers-a" {
			t.Errorf("%s: AdditionalPackages is shared with the layer", name)
		}
	}
}

// A layer that inherits packageOperation still has its own overlayPolicy fields
// checked when it loads, so an error in an intermediate layer names that file
// rather than surfacing only on the merged template.
func TestLoadAndMergeTemplate_LayerPolicyErrorNamesLayer(t *testing.T) {
	const head = "image:\n  name: t\n  version: \"1.0\"\n" +
		"target:\n  os: ubuntu\n  dist: ubuntu24\n  arch: x86_64\n  imageType: raw\n"
	const baseline = "baseline:\n  mode: overlay\n  source:\n    path: /path/to/baseline.raw\n"
	dir := t.TempDir()
	files := map[string]string{
		"common.yml": head + baseline + "overlayPolicy:\n  packageOperation: additive-and-upgrade\n",
		"family.yml": "extends: common.yml\n" + head + baseline + "overlayPolicy:\n  kernelCmdline: \"a$(reboot)\"\n",
		"board.yml":  "extends: family.yml\n" + head,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}
	_, err := LoadAndMergeTemplate(filepath.Join(dir, "board.yml"))
	if err == nil || !strings.Contains(err.Error(), "family.yml") || !strings.Contains(err.Error(), "kernelCmdline") {
		t.Fatalf("error = %v, want a kernelCmdline error naming family.yml", err)
	}
}

// The *Set flags come from the keys the YAML spelled out, so an explicit false is
// told apart from a key that was left out.
func TestOverlayPolicy_UnmarshalRecordsSetKeys(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                              string
		yaml                              string
		downgrade, removal, kernelUpgrade bool // the *Set flags
		kernelUpgradeValue                bool
	}{
		{name: "no opt-in keys", yaml: "packageOperation: additive-only\n"},
		{name: "explicit false", yaml: "allowKernelUpgrade: false\n", kernelUpgrade: true},
		{name: "explicit true", yaml: "allowKernelUpgrade: true\n", kernelUpgrade: true, kernelUpgradeValue: true},
		{name: "several keys", yaml: "allowDowngrade: false\nallowPackageRemoval: true\n", downgrade: true, removal: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var p OverlayPolicy
			if err := yaml.Unmarshal([]byte(tt.yaml), &p); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			if p.allowDowngradeSet != tt.downgrade || p.allowPackageRemovalSet != tt.removal ||
				p.allowKernelUpgradeSet != tt.kernelUpgrade {
				t.Errorf("set flags = (%v, %v, %v), want (%v, %v, %v)", p.allowDowngradeSet,
					p.allowPackageRemovalSet, p.allowKernelUpgradeSet, tt.downgrade, tt.removal, tt.kernelUpgrade)
			}
			if p.AllowKernelUpgrade != tt.kernelUpgradeValue {
				t.Errorf("AllowKernelUpgrade = %v, want %v", p.AllowKernelUpgrade, tt.kernelUpgradeValue)
			}
		})
	}
}

// A layer that sets an opt-in to false keeps that key when saved, so reloading it
// does not inherit the parent's true value again.
func TestOverlayPolicy_MarshalKeepsExplicitFalse(t *testing.T) {
	t.Parallel()
	const doc = "packageOperation: additive-and-upgrade\nallowPackageRemoval: false\nallowKernelUpgrade: true\n"
	var p OverlayPolicy
	if err := yaml.Unmarshal([]byte(doc), &p); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out, err := yaml.Marshal(&p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{"allowPackageRemoval: false", "allowKernelUpgrade: true"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("saved policy lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(string(out), "allowDowngrade") {
		t.Errorf("a key the layer never set must stay out:\n%s", out)
	}
	var reloaded OverlayPolicy
	if err := yaml.Unmarshal(out, &reloaded); err != nil {
		t.Fatalf("reload: %v", err)
	}
	parent := &OverlayPolicy{PackageOperation: "additive-and-upgrade", AllowPackageRemoval: true, allowPackageRemovalSet: true}
	if got := mergeOverlayPolicy(parent, &reloaded); got.AllowPackageRemoval {
		t.Errorf("reloaded layer inherited the parent's allowPackageRemoval: %+v", got)
	}
}
