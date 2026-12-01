package overlay

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/display"
)

// ImageBuilder is the overlay build lifecycle the providers drive: Preprocess opens
// the baseline and resolves the packages, Build applies the overlay, Postprocess
// writes the artifact and always releases everything it opened.
type ImageBuilder interface {
	Preprocess() error
	Build() error
	Postprocess(buildErr error) error
	Timings() []StageTiming
}

// NewImageBuilder returns the builder for the template's baseline: the ISO builder
// for an installer ISO baseline, the disk image builder otherwise.
func NewImageBuilder(template *config.ImageTemplate) (ImageBuilder, error) {
	if template != nil && template.IsISOOverlay() {
		return NewISOBuilder(template)
	}
	return NewBuilder(template)
}

// ISOBuilder overlays an installer ISO and writes an ISO. The ISO's root filesystem
// layers are mounted read-only under an overlayfs, the usual overlay stages run
// against that root, and what they change becomes one more squashfs layer that the
// installer is told to use. Packages are not installed into the layer: they go into
// the ISO's package pool, from where the installer installs them offline.
type ISOBuilder struct {
	template *config.ImageTemplate
	workDir  string
	stage    string // files to add to the ISO, laid out as in the ISO
	session  *isoSession
	signer   *poolSigner

	info     *BaselineInfo
	baseline []BaselinePackage
	plan     *ResolutionPlan
	report   *PreflightReport
	pool     poolOutcome

	preprocessed    bool
	built           bool
	emittedArtifact string
	timings         []StageTiming
}

// poolOutcome records what the pool stage did, for the layer and autoinstall stages.
type poolOutcome struct {
	suite   string
	changed bool
}

// NewISOBuilder constructs the builder for a template whose baseline is an ISO.
func NewISOBuilder(template *config.ImageTemplate) (*ISOBuilder, error) {
	ing, err := NewIngestor(template)
	if err != nil {
		return nil, err
	}
	if !template.IsISOOverlay() {
		return nil, fmt.Errorf("template does not overlay an ISO (baseline.source.format is not %q)", config.BaselineFormatISO)
	}
	session := newISOSession(filepath.Join(ing.workDir, "iso-session"))
	session.wantSource = template.ISOSource()
	return &ISOBuilder{
		template: template,
		workDir:  ing.workDir,
		stage:    filepath.Join(ing.workDir, "iso-stage"),
		session:  session,
	}, nil
}

func (b *ISOBuilder) timeStage(stage string, fn func() error) error {
	start := nowFn()
	err := fn()
	b.timings = append(b.timings, StageTiming{Stage: stage, Duration: nowFn().Sub(start)})
	return err
}

// Timings returns the per-stage durations recorded so far, in execution order.
func (b *ISOBuilder) Timings() []StageTiming {
	return append([]StageTiming(nil), b.timings...)
}

func (b *ISOBuilder) root() string { return b.session.rootMount }

// Preprocess opens the ISO, inspects its root filesystem and resolves and checks
// the packages to add.
func (b *ISOBuilder) Preprocess() (err error) {
	if b.preprocessed {
		return fmt.Errorf("overlay build: Preprocess already ran")
	}
	defer func() {
		if err != nil {
			b.release()
		}
	}()
	var isoPath string
	if err = b.timeStage("Acquire Baseline ISO", func() error {
		var aerr error
		isoPath, aerr = acquireISO(b.template.Baseline.Source, filepath.Join(b.workDir, "download"))
		return aerr
	}); err != nil {
		return fmt.Errorf("overlay preprocess: %w", err)
	}
	if err = b.timeStage("Mount Baseline ISO", func() error {
		if rerr := b.resetWorkspace(); rerr != nil {
			return rerr
		}
		return b.session.open(isoPath)
	}); err != nil {
		return fmt.Errorf("overlay preprocess: %w", err)
	}
	return b.resolve()
}

// resetWorkspace removes what an earlier build left behind. It must run before
// anything is mounted, and it unmounts what a killed build left mounted first:
// removing a tree through a live mount would delete real files.
func (b *ISOBuilder) resetWorkspace() error {
	if err := unmountStale(b.session.dir, b.stage); err != nil {
		return fmt.Errorf("clear the workspace: %w", err)
	}
	for _, d := range []string{b.session.dir, b.stage} {
		if err := os.RemoveAll(d); err != nil {
			return fmt.Errorf("clear the workspace %s: %w", d, err)
		}
	}
	return os.MkdirAll(b.stage, 0o700)
}

// resolve inspects the baseline root and plans the packages, with the same checks
// as an image overlay.
func (b *ISOBuilder) resolve() error {
	steps := []struct {
		name string
		run  func() error
	}{
		{"Inspect Baseline", func() (err error) {
			b.info, b.baseline, err = builderDetectFn(b.root(), b.template.Target)
			return err
		}},
		{"Validate Users", func() error { return builderValidateUsersFn(b.template, b.root()) }},
		{"Resolve Packages", func() (err error) {
			b.plan, err = builderResolveFn(b.template, b.info, b.baseline)
			return err
		}},
		{"Preflight", func() (err error) {
			b.report, err = builderPreflightFn(b.info, b.baseline, b.plan, b.template.OverlayPolicy)
			return err
		}},
	}
	for _, s := range steps {
		if err := b.timeStage(s.name, s.run); err != nil {
			return fmt.Errorf("overlay preprocess: %s: %w", strings.ToLower(s.name), err)
		}
	}
	builderPrintPlanFn(ComputePackageStats(b.baseline, b.plan, b.report))
	b.preprocessed = true
	return nil
}

// Build applies the overlay to the ISO's root filesystem and stages the packages
// for the ISO's pool. Nothing is installed into the root: packages are only
// removed from it (a replaced kernel), and added through the pool.
func (b *ISOBuilder) Build() error {
	if !b.preprocessed {
		return fmt.Errorf("overlay build: Build called before a successful Preprocess")
	}
	if b.built {
		return fmt.Errorf("overlay build: Build already ran")
	}
	stages := []struct {
		name string
		run  func() error
	}{
		{"Remove Baseline Packages", b.removeBaselinePackages},
		{"Users", func() error { return builderCreateUsersFn(b.template, b.root()) }},
		{"Configurations", func() error { return builderConfigureFn(b.template, b.root()) }},
		{"Proxy", b.configureProxy},
		{"Additional Files (pre-initramfs)", func() error {
			return builderAddFilesFn(b.template, b.root(), config.AdditionalFileStagePreInitramfs)
		}},
		{"Additional Files", func() error {
			return builderAddFilesFn(b.template, b.root(), config.AdditionalFileStageDefault)
		}},
		{"Stage Package Pool", b.stagePool},
		{"Boot Settings", b.writeBootSettings},
	}
	for _, s := range stages {
		if err := b.timeStage(s.name, s.run); err != nil {
			return fmt.Errorf("overlay build: %s: %w", strings.ToLower(s.name), err)
		}
	}
	b.built = true
	return nil
}

// removeBaselinePackages removes the packages the preflight approved for removal
// (the replaced kernel family) from the root. Approved downgrades, with the new
// packages they need, are installed here too, because the installer cannot
// downgrade (see isodowngrade.go). The rest of the plan reaches the system through
// the pool.
func (b *ISOBuilder) removeBaselinePackages() error {
	set, err := downgradeInstallSet(b.plan, b.report, b.baseline, packagingArch(b.info.Arch, b.info.PackageManager))
	if err != nil {
		return err
	}
	if len(set) > 0 {
		log.Infof("ISO overlay: installing %d package(s) in the overlay layer because the installer cannot downgrade", len(set))
	}
	layerPlan := *b.plan
	layerPlan.ToInstall = set
	_, err = builderInstallFn(b.info, b.root(), &layerPlan, b.report)
	return err
}

func (b *ISOBuilder) configureProxy() error {
	if b.template.SystemConfig.Proxy.IsEmpty() {
		return nil
	}
	return builderProxyFn(b.root(), b.template.SystemConfig.Proxy)
}

// stagePool adds the plan's packages to the ISO's pool in the staging tree, signs
// the changed index with a one-time key, and makes the root trust that key.
func (b *ISOBuilder) stagePool() error {
	sources, err := b.readRootFile(isoCdromSourcesRel)
	if err != nil {
		return err
	}
	suite, err := poolSuite(b.session.isoMount, sources)
	if err != nil {
		return err
	}
	debs, err := poolDebsFromPlan(b.plan)
	if err != nil {
		return err
	}
	pool := &isoPool{isoRoot: b.session.isoMount, stage: b.stage, suite: suite}
	written, skipped, err := pool.add(debs)
	if err != nil {
		return err
	}
	b.pool = poolOutcome{suite: suite, changed: len(written) > 0}
	log.Infof("ISO overlay: added %d file(s) to the ISO's package pool; %d package(s) already there", len(written), len(skipped))
	if !b.pool.changed {
		return nil
	}
	return b.signPool(sources)
}

// signPool signs the staged Release file and writes the apt source that trusts it.
func (b *ISOBuilder) signPool(existingSources string) error {
	signer, err := newPoolSigner()
	if err != nil {
		return err
	}
	b.signer = signer
	release := filepath.Join(b.stage, "dists", b.pool.suite, "Release")
	if err := signer.signDetached(release, release+".gpg"); err != nil {
		return err
	}
	key, err := signer.publicKey()
	if err != nil {
		return err
	}
	// An ISO that ships cdrom.sources (26.04) has the installed system's apt trust the
	// pool through that file's Signed-By. One that ships none (24.04) has its
	// installer write the pool's source itself, without a Signed-By, so the key is
	// trusted through trusted.gpg.d instead. The private half is deleted when the
	// build ends, so nothing can be signed with the trusted key afterwards.
	if strings.TrimSpace(existingSources) == "" {
		return b.writeRootFile(isoTrustedKeyRel, []byte(key))
	}
	return b.writeRootFile(isoCdromSourcesRel, []byte(cdromSourcesWithKey(existingSources, key)))
}

// readRootFile returns the content of a file of the image, or "" when it is not
// there. The path is resolved inside the image: the ISO is not trusted, and a link
// in it must not make root read a file of the host.
func (b *ISOBuilder) readRootFile(rel string) (string, error) { return readFileInRoot(b.root(), rel) }

// writeRootFile writes a file of the image. Links above it are resolved inside the
// image, and a link at the file itself is replaced, never followed: root's write
// must not land on a path of the host.
func (b *ISOBuilder) writeRootFile(rel string, content []byte) error {
	return writeFileInRoot(b.root(), rel, content)
}

func readFileInRoot(root, rel string) (string, error) {
	host, err := resolveInRoot(root, "/"+rel)
	if err != nil {
		return "", nil // not there, or not a regular file inside the image
	}
	data, err := os.ReadFile(host)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", rel, err)
	}
	return string(data), nil
}

func writeFileInRoot(root, rel string, content []byte) error {
	dst, err := confinedChrootDest(root, "/"+rel)
	if err != nil {
		return fmt.Errorf("write %s: %w", rel, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(dst), err)
	}
	if err := replaceFinalSymlink(dst); err != nil {
		return err
	}
	if err := os.WriteFile(dst, content, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", rel, err)
	}
	return nil
}

// writeBootSettings writes the template's kernel command line and default boot
// entry as a GRUB drop-in, which the installed system's grub-mkconfig reads.
func (b *ISOBuilder) writeBootSettings() error {
	content := grubDropIn(b.template.OverlayPolicy)
	if content == "" {
		return nil
	}
	return b.writeRootFile(isoGrubDropInRel, []byte(content))
}

// Postprocess writes the ISO when the build succeeded, and always releases the
// mounts and the signing key.
func (b *ISOBuilder) Postprocess(buildErr error) (err error) {
	defer func() {
		cerr := b.release()
		if err != nil && b.emittedArtifact != "" {
			removeEmittedArtifacts(b.emittedArtifact, b.template)
		}
		switch {
		case cerr == nil:
		case err != nil:
			log.Warnf("ISO overlay postprocess: cleanup failed (masked by an earlier error): %v", cerr)
		case buildErr != nil:
			err = errors.Join(buildErr, fmt.Errorf("overlay postprocess: cleanup failed: %w", cerr))
		default:
			err = fmt.Errorf("overlay postprocess: cleanup failed: %w", cerr)
		}
	}()
	if buildErr != nil || !b.built {
		return nil
	}
	return b.emit()
}

// emit builds the layer, the catalog, the autoinstall file and the ISO, and places
// the ISO and its SBOMs in the build directory.
func (b *ISOBuilder) emit() error {
	if b.template.InspectEnabled {
		log.Warnf("ISO overlay: --inspect is not supported for an ISO; no inspection report is written")
	}
	var sbom *overlaySBOMArtifacts
	if err := b.timeStage("Generate SBOM", func() (serr error) {
		sbom, serr = builderSBOMFn(b.template, b.info, b.root(), b.plan, b.report)
		return serr
	}); err != nil {
		return fmt.Errorf("overlay postprocess: SBOM generation failed: %w", err)
	}
	if err := b.timeStage("Build Overlay Layer", b.buildLayer); err != nil {
		return fmt.Errorf("overlay postprocess: %w", err)
	}
	if err := b.timeStage("Verify Package Pool", func() error { return poolVerifyFn(b) }); err != nil {
		return fmt.Errorf("overlay postprocess: %w", err)
	}
	out := filepath.Join(b.workDir, "iso-out", "overlay.iso")
	if err := b.timeStage("Write ISO", func() error { return b.writeISO(out) }); err != nil {
		return fmt.Errorf("overlay postprocess: %w", err)
	}
	return b.timeStage("Emit Artifact", func() error {
		final, err := b.placeISO(out, sbom)
		if err != nil {
			return fmt.Errorf("overlay postprocess: failed to emit the ISO: %w", err)
		}
		b.emittedArtifact = final
		log.Infof("Overlay build complete: emitted %s", final)
		display.PrintImageDirectorySummary(filepath.Dir(final), "ISO")
		return nil
	})
}

// buildLayer turns the overlay's changes into a squashfs layer and stages it with
// the installer's catalog, the autoinstall file and the checksums.
func (b *ISOBuilder) buildLayer() error {
	if err := b.session.releaseRoot(); err != nil {
		return fmt.Errorf("release the overlay root before reading its changes: %w", err)
	}
	// The mount point the package install bound its artifacts to is no part of the image.
	_ = os.Remove(filepath.Join(b.session.upperDir, chrootArtifactDir))

	layerName := b.template.ISOLayerName()
	layerFile := overlayLayerFile(b.session.stackBase, layerName)
	if err := isoSquashFn(b.session.upperDir, filepath.Join(b.stage, isoCasperDir, layerFile)); err != nil {
		return err
	}
	kernel, packages := poolInstallSet(b.template, b.plan)
	catalog, err := b.session.catalog.addOverlaySource(b.session.source, layerFile, layerName, kernel)
	if err != nil {
		return err
	}
	if err := writeStaged(b.stage, isoCasperDir+"/install-sources.yaml", catalog); err != nil {
		return err
	}
	autoinstall, err := renderAutoinstall(b.session.source.ID+"-"+layerName, kernel, packages, b.session.source.Variant == isoServerVariant)
	if err != nil {
		return err
	}
	if _, statErr := os.Stat(filepath.Join(b.session.isoMount, isoAutoinstallRel)); statErr == nil {
		log.Warnf("ISO overlay: the ISO already has /%s; the overlay replaces it", isoAutoinstallRel)
	}
	if err := writeStaged(b.stage, isoAutoinstallRel, autoinstall); err != nil {
		return err
	}
	return b.writeChecksums()
}

// writeChecksums brings md5sum.txt up to date for every staged file.
func (b *ISOBuilder) writeChecksums() error {
	var rels []string
	err := filepath.WalkDir(b.stage, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || d.IsDir() {
			return werr
		}
		rel, rerr := filepath.Rel(b.stage, p)
		if rerr == nil && rel != isoMD5SumsRel {
			rels = append(rels, filepath.ToSlash(rel))
		}
		return rerr
	})
	if err != nil {
		return fmt.Errorf("list the staged files: %w", err)
	}
	existing, err := os.ReadFile(filepath.Join(b.session.isoMount, isoMD5SumsRel))
	if errors.Is(err, fs.ErrNotExist) {
		return nil // an ISO without md5sum.txt has nothing to keep true
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", isoMD5SumsRel, err)
	}
	sums, err := updateMD5Sums(existing, b.stage, rels)
	if err != nil {
		return err
	}
	return writeStaged(b.stage, isoMD5SumsRel, sums)
}

// writeISO writes the new ISO to out from the original's files and the staged ones.
func (b *ISOBuilder) writeISO(out string) error {
	if err := os.RemoveAll(filepath.Dir(out)); err != nil {
		return fmt.Errorf("clear %s: %w", filepath.Dir(out), err)
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(out), err)
	}
	tree, err := b.session.mountMergedTree(b.stage)
	if err != nil {
		return err
	}
	return isoRepackFn(b.session.isoPath, tree, out)
}

// placeISO moves the ISO into the build directory and writes the SBOM sidecars.
func (b *ISOBuilder) placeISO(out string, sbom *overlaySBOMArtifacts) (string, error) {
	buildDir, err := overlayImageBuildDir(b.template)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(buildDir, 0o700); err != nil {
		return "", fmt.Errorf("create the image build directory %s: %w", buildDir, err)
	}
	base := fmt.Sprintf("%s-%s", b.template.GetImageName(), overlayImageVersion(b.template, b.info))
	final := filepath.Join(buildDir, base+".iso")
	if err := moveFile(out, final); err != nil {
		return "", fmt.Errorf("move %s to %s: %w", out, final, err)
	}
	if err := emitOverlaySBOMs(buildDir, base, final, sbom); err != nil {
		return "", err
	}
	return final, nil
}

// release unmounts everything, deletes the signing key, and removes the workspace
// unless debugging keeps it. The workspace is only removed once nothing is mounted
// in it: removing it through a live mount would delete the mounted files.
func (b *ISOBuilder) release() error {
	if b.signer != nil {
		b.signer.close()
		b.signer = nil
	}
	if err := b.session.teardown(); err != nil {
		return err
	}
	if config.IsDebugMode() {
		return nil
	}
	var errs []error
	for _, d := range []string{b.session.dir, b.stage, filepath.Join(b.workDir, "iso-out")} {
		if err := os.RemoveAll(d); err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", d, err))
		}
	}
	return errors.Join(errs...)
}
