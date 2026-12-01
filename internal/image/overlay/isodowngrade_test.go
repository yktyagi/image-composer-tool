package overlay

import (
	"errors"
	"strings"
	"testing"
)

func stubDependencies(t *testing.T, deps []ArtifactDependency, err error) {
	t.Helper()
	old := readOverlayArtifactDependencies
	readOverlayArtifactDependencies = func(PackageManager, *ResolutionPlan) ([]ArtifactDependency, error) { return deps, err }
	t.Cleanup(func() { readOverlayArtifactDependencies = old })
}

func edge(pkg string, alts ...string) ArtifactDependency {
	d := ArtifactDependency{Package: pkg}
	for _, a := range alts {
		d.Alternatives = append(d.Alternatives, DependencyAlternative{Name: a})
	}
	return d
}

func edgeVersioned(pkg, dep, op, ver string) ArtifactDependency {
	return ArtifactDependency{Package: pkg, Alternatives: []DependencyAlternative{{Name: dep, Constraint: &VersionConstraint{Op: op, Ver: ver}}}}
}

func installedPkg(name, version string) BaselinePackage {
	return BaselinePackage{Name: name, Version: version, Arch: "amd64", Installed: true}
}

func names(pkgs []ResolvedPackage) string {
	var out []string
	for _, p := range pkgs {
		out = append(out, p.Name)
	}
	return strings.Join(out, ",")
}

func TestDowngradeInstallSetWithoutDowngradesIsEmpty(t *testing.T) {
	// No dependency read may happen: the seam would fail the test if it did.
	stubDependencies(t, nil, errors.New("must not be called"))
	plan := &ResolutionPlan{ToInstall: []ResolvedPackage{{Name: "hello"}}}
	got, err := downgradeInstallSet(plan, &PreflightReport{Actions: []PlannedAction{{Type: ActionAdd, Package: "hello"}}}, nil, "amd64")
	if err != nil || got != nil {
		t.Fatalf("got %v, %v; want nothing", got, err)
	}
}

func TestDowngradeInstallSetAddsTheNewPackagesItNeeds(t *testing.T) {
	stubDependencies(t, []ArtifactDependency{
		edge("gst-bad", "libgst-bad", "libgst-bad-alt"), // the first alternative is in the plan
		edge("libgst-bad", "libgst-extra"),              // reached through a dependency
		edge("libgst-extra", "libc6"),                   // the baseline has libc6: not in the plan
		edge("unrelated", "libother"),
	}, nil)
	plan := &ResolutionPlan{ToInstall: []ResolvedPackage{
		{Name: "libgst-extra"},
		{Name: "libgst-bad"},
		{Name: "libother"},
		{Name: "gst-bad"},
		{Name: "unrelated"},
	}}
	report := &PreflightReport{Actions: []PlannedAction{
		{Type: ActionDowngrade, Package: "gst-bad"},
		{Type: ActionAdd, Package: "unrelated"},
	}}
	got, err := downgradeInstallSet(plan, report, nil, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if want := "libgst-extra,libgst-bad,gst-bad"; names(got) != want {
		t.Fatalf("set = %s, want %s (the plan's order, only what the downgrade needs)", names(got), want)
	}
}

func TestDowngradeInstallSetFollowsProvidedNames(t *testing.T) {
	stubDependencies(t, []ArtifactDependency{edge("app", "virtual-abi")}, nil)
	plan := &ResolutionPlan{ToInstall: []ResolvedPackage{
		{Name: "app"},
		{Name: "impl", Provides: []string{"virtual-abi"}},
	}}
	got, err := downgradeInstallSet(plan, &PreflightReport{Actions: []PlannedAction{{Type: ActionDowngrade, Package: "app"}}}, nil, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if names(got) != "app,impl" {
		t.Fatalf("set = %s, want the package that provides the capability", names(got))
	}
}

func TestDowngradeInstallSetReportsAFailedDependencyRead(t *testing.T) {
	stubDependencies(t, nil, errors.New("no artifact"))
	plan := &ResolutionPlan{ToInstall: []ResolvedPackage{{Name: "app"}}}
	_, err := downgradeInstallSet(plan, &PreflightReport{Actions: []PlannedAction{{Type: ActionDowngrade, Package: "app"}}}, nil, "amd64")
	if err == nil || !strings.Contains(err.Error(), "no artifact") {
		t.Fatalf("err = %v; a downgrade whose dependencies are unknown must not proceed", err)
	}
}

func TestRemoveBaselinePackagesInstallsOnlyTheDowngradeSet(t *testing.T) {
	stubDependencies(t, []ArtifactDependency{edge("gst-bad", "libgst")}, nil)
	var got []string
	old := builderInstallFn
	builderInstallFn = func(_ *BaselineInfo, root string, p *ResolutionPlan, rep *PreflightReport) (*InstallResult, error) {
		got = append(got, names(p.ToInstall))
		if root != "/root-mount" || len(rep.ToRemove) != 1 {
			t.Errorf("root = %q, ToRemove = %v", root, rep.ToRemove)
		}
		return &InstallResult{}, nil
	}
	t.Cleanup(func() { builderInstallFn = old })

	plan := &ResolutionPlan{ToInstall: []ResolvedPackage{{Name: "libgst"}, {Name: "gst-bad"}, {Name: "hello"}}}
	b := &ISOBuilder{
		plan:    plan,
		report:  &PreflightReport{ToRemove: []string{"linux-image-old"}, Actions: []PlannedAction{{Type: ActionDowngrade, Package: "gst-bad"}}},
		info:    &BaselineInfo{Arch: "x86_64", PackageManager: PackageManagerAPT},
		session: &isoSession{rootMount: "/root-mount"},
	}
	if err := b.removeBaselinePackages(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "libgst,gst-bad" {
		t.Fatalf("install saw %v, want the downgrade and its dependency only", got)
	}
	if names(plan.ToInstall) != "libgst,gst-bad,hello" {
		t.Fatalf("the builder's own plan must stay whole for the pool, got %s", names(plan.ToInstall))
	}
}

func TestDowngradeInstallSetLeavesDependenciesTheBaselineSatisfies(t *testing.T) {
	// gst-bad needs libva2 (>= 1.0). The baseline has libva2 1.5, which is enough, and
	// the plan also upgrades libva2 to 2.0. That upgrade belongs to the pool: pulling it
	// into the layer would leave the packages that move with libva2 behind.
	stubDependencies(t, []ArtifactDependency{
		edgeVersioned("gst-bad", "libva2", ">=", "1.0"),
		edge("gst-bad", "libnew"),
	}, nil)
	plan := &ResolutionPlan{ToInstall: []ResolvedPackage{
		{Name: "libva2", Version: "2.0", Arch: "amd64"},
		{Name: "libnew", Version: "1", Arch: "amd64"},
		{Name: "gst-bad", Version: "1.28-ppa", Arch: "amd64"},
	}}
	report := &PreflightReport{Actions: []PlannedAction{
		{Type: ActionDowngrade, Package: "gst-bad"},
		{Type: ActionUpgrade, Package: "libva2", CurrentVersion: "1.5"},
		{Type: ActionAdd, Package: "libnew"},
	}}
	got, err := downgradeInstallSet(plan, report, []BaselinePackage{installedPkg("libva2", "1.5")}, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if names(got) != "libnew,gst-bad" {
		t.Fatalf("set = %s, want libnew (absent from the baseline) and gst-bad, without the libva2 upgrade", names(got))
	}
}

func TestDowngradeInstallSetPullsAnUpgradeTheBaselineCannotSatisfy(t *testing.T) {
	stubDependencies(t, []ArtifactDependency{edgeVersioned("gst-bad", "libva2", ">=", "2.0")}, nil)
	plan := &ResolutionPlan{ToInstall: []ResolvedPackage{
		{Name: "libva2", Version: "2.0", Arch: "amd64"},
		{Name: "gst-bad", Version: "1.28-ppa", Arch: "amd64"},
	}}
	report := &PreflightReport{Actions: []PlannedAction{
		{Type: ActionDowngrade, Package: "gst-bad"},
		{Type: ActionUpgrade, Package: "libva2", CurrentVersion: "1.5"},
	}}
	got, err := downgradeInstallSet(plan, report, []BaselinePackage{installedPkg("libva2", "1.5")}, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if names(got) != "libva2,gst-bad" {
		t.Fatalf("set = %s; the baseline's libva2 1.5 does not satisfy (>= 2.0), so the upgrade is needed in the layer", names(got))
	}
}
