package overlay

import "fmt"

// The installer installs the pool's packages on top of the layers, and it will not
// replace a package with an older version. A package the preflight approved as a
// downgrade (overlayPolicy.allowDowngrade) is therefore installed in the overlay
// layer, where the existing deb install step downgrades it in place and audits the
// dependencies of the packages around it. Everything else still goes through the
// pool.

// downgradeInstallSet returns the packages to install in the layer: the approved
// downgrades and the plan packages they need that the baseline cannot already
// provide. Without them dpkg would leave a downgraded package unconfigured. A
// dependency the baseline satisfies is left to the pool, even when the plan upgrades
// that package: pulling an upgrade into the layer without the packages that move
// in step with it would break them. The result keeps the plan's order; the deb
// install step retries in passes, so it does not have to be dependency order.
func downgradeInstallSet(plan *ResolutionPlan, report *PreflightReport, baseline []BaselinePackage, nativeArch string) ([]ResolvedPackage, error) {
	if plan == nil || report == nil {
		return nil, nil
	}
	want := map[string]bool{}
	for _, a := range report.Actions {
		if a.Type == ActionDowngrade {
			want[a.Package] = true
		}
	}
	if len(want) == 0 {
		return nil, nil
	}
	deps, err := readOverlayArtifactDependencies(PackageManagerAPT, plan)
	if err != nil {
		return nil, fmt.Errorf("read the dependencies of the downgraded packages: %w", err)
	}
	edges := map[string][]ArtifactDependency{}
	for _, d := range deps {
		edges[d.Package] = append(edges[d.Package], d)
	}
	index := retainedPackageIndex(baseline)
	// A dependency names a package or a capability it provides.
	provider := map[string][]string{}
	arch := map[string]string{}
	for _, rp := range plan.ToInstall {
		arch[rp.Name] = rp.Arch
		provider[rp.Name] = append(provider[rp.Name], rp.Name)
		for _, p := range rp.Provides {
			provider[p] = append(provider[p], rp.Name)
		}
	}

	inSet := map[string]bool{}
	queue := make([]string, 0, len(want))
	for name := range want {
		inSet[name] = true
		queue = append(queue, name)
	}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		owner := BaselinePackage{Name: name, Arch: arch[name]}
		for _, edge := range edges[name] {
			if retainedRequirementSatisfied(owner, edge, index, nativeArch) {
				continue
			}
			for _, alt := range edge.Alternatives {
				for _, p := range provider[alt.Name] {
					if !inSet[p] {
						inSet[p] = true
						queue = append(queue, p)
					}
				}
			}
		}
	}

	var out []ResolvedPackage
	for _, rp := range plan.ToInstall {
		if inSet[rp.Name] {
			out = append(out, rp)
		}
	}
	return out, nil
}
