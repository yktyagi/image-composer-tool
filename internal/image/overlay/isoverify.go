package overlay

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/open-edge-platform/image-composer-tool/internal/utils/shell"
)

// The installer installs the packages named in autoinstall.yaml from the media's
// pool alone, one at a time, and stops with "Something went wrong" when apt cannot.
// Without a check the first sign of a missing dependency is an install that has
// already run for twenty minutes. So before the ISO is written, the installer's
// apt step is tried against the new pool in a throwaway root, in simulation: the
// ISO's layers with the new layer on top, and the ISO plus the staged pool at /cdrom.

// Seams over the impure steps, so the stage is unit-testable.
var (
	poolVerifyFn = (*ISOBuilder).verifyPool
	// isoChrootFn runs a command in the throwaway root.
	isoChrootFn = func(root, cmd string) (string, error) {
		return shell.ExecCmd(cmd, true, root, []string{"DEBIAN_FRONTEND=noninteractive", "LANG=C"})
	}
)

const (
	verifyAptDir   = "etc/apt/ict-verify"
	verifyListsDir = "var/lib/apt/ict-verify-lists"

	// aptOnlyCdrom makes apt use the pool alone, like the installer, and keeps it from
	// locking or caching anything.
	aptOnlyCdrom = "apt-get -y -o Dir::Etc::SourceList=/dev/null -o Dir::Etc::SourceParts=/" + verifyAptDir +
		" -o Dir::State::Lists=/" + verifyListsDir + " -o APT::Sandbox::User=root -o Debug::NoLocking=1" +
		" -o Dir::Cache::pkgcache= -o Dir::Cache::srcpkgcache="

	// maxReportedPins bounds the packages named in the error.
	maxReportedPins = 8
)

// verifyPool fails the build when the packages autoinstall.yaml names cannot all be
// installed from the pool.
func (b *ISOBuilder) verifyPool() error {
	kernel, packages := poolInstallSet(b.template, b.plan)
	pins := packages
	if kernel != "" {
		pins = append([]string{kernel}, packages...)
	}
	if len(pins) == 0 {
		return nil
	}
	tree, err := b.session.mountMergedTree(b.stage)
	if err != nil {
		return err
	}
	layer := filepath.Join(b.stage, isoCasperDir, overlayLayerFile(b.session.stackBase, b.template.ISOLayerName()))
	root, release, err := b.session.mountScratchRoot(layer, tree)
	if err != nil {
		return fmt.Errorf("verify the package pool: %w", err)
	}
	problem := checkInstallable(root, b.pool.suite, pins)
	if rerr := release(); rerr != nil {
		return errors.Join(problem, fmt.Errorf("verify the package pool: cleanup: %w", rerr))
	}
	return problem
}

// checkInstallable simulates the installation of pins in root, which has the pool at
// /cdrom, and names the packages apt cannot install. It uses the pool's source the
// way the installed system will: the layer's cdrom.sources when it has one, else the
// source the installer itself writes (Ubuntu 24.04), which has no Signed-By and so
// relies on the key in trusted.gpg.d.
func checkInstallable(root, suite string, pins []string) error {
	sources, err := readFileInRoot(root, isoCdromSourcesRel)
	if err != nil {
		return err
	}
	if sources != "" {
		err = writeFileInRoot(root, verifyAptDir+"/cdrom.sources", []byte(sources))
	} else {
		err = writeFileInRoot(root, verifyAptDir+"/installer.list", []byte("deb [check-date=no] file:///cdrom "+suite+" main restricted\n"))
	}
	if err != nil {
		return err
	}
	if err := writeFileInRoot(root, verifyListsDir+"/partial/.keep", nil); err != nil {
		return err
	}
	if out, err := isoChrootFn(root, aptOnlyCdrom+" update"); err != nil {
		return fmt.Errorf("verify the package pool: apt cannot read the pool (its index or signature is wrong): %w%s", err, formatCommandOutput(out))
	}
	quoted := make([]string, len(pins))
	for i, p := range pins {
		quoted[i] = shell.QuoteArg(p)
	}
	out, err := isoChrootFn(root, aptOnlyCdrom+" -s install "+strings.Join(quoted, " "))
	if err == nil {
		return nil
	}
	// Name the packages the installer would stop on: it installs them one by one.
	var failing []string
	for _, pin := range pins {
		pout, perr := isoChrootFn(root, aptOnlyCdrom+" -s install "+shell.QuoteArg(pin))
		if perr == nil {
			continue
		}
		reason := aptProblemLines(pout, 4)
		failing = append(failing, fmt.Sprintf("  %s\n      %s", pin, strings.Join(reason, "\n      ")))
	}
	var b strings.Builder
	b.WriteString("the package pool cannot install what the installer will ask for, so the installed ISO would stop part way (the installer works offline, from the media).")
	if len(failing) == 0 {
		fmt.Fprintf(&b, " Each package installs alone, but not together:\n      %s", strings.Join(aptProblemLines(out, 8), "\n      "))
	} else {
		b.WriteString(" The installer would stop at:\n")
		if len(failing) > maxReportedPins {
			fmt.Fprintf(&b, "%s\n  ... and %d more\n", strings.Join(failing[:maxReportedPins], "\n"), len(failing)-maxReportedPins)
		} else {
			b.WriteString(strings.Join(failing, "\n") + "\n")
		}
		b.WriteString("Add the packages they depend on to the template, or drop the packages that need them.")
	}
	return errors.New(b.String())
}

// aptProblemLines picks the lines of apt's output that say why a package cannot be
// installed.
func aptProblemLines(out string, max int) []string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "E:") || strings.Contains(t, "Depends:") || strings.Contains(t, "Breaks:") ||
			strings.Contains(t, "Conflicts:") || strings.Contains(t, "not installable") || strings.Contains(t, "unmet dependencies") {
			lines = append(lines, t)
			if len(lines) == max {
				break
			}
		}
	}
	if len(lines) == 0 {
		lines = []string{"apt gave no reason"}
	}
	return lines
}
