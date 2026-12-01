package overlay

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeApt answers the commands the pool check runs in the throwaway root. fail maps
// a package pin to the apt output printed when that package alone cannot install;
// failAll makes the combined simulation fail.
type fakeApt struct {
	cmds    []string
	fail    map[string]string
	failAll string
	update  error
}

func (f *fakeApt) run(_, cmd string) (string, error) {
	f.cmds = append(f.cmds, cmd)
	if strings.HasSuffix(cmd, " update") {
		return "", f.update
	}
	_, args, ok := strings.Cut(cmd, "-s install ")
	if !ok {
		return "", nil
	}
	var pins []string
	for _, a := range strings.Fields(args) {
		pins = append(pins, strings.Trim(a, "'"))
	}
	for _, pin := range pins {
		if out, bad := f.fail[pin]; bad {
			if len(pins) == 1 {
				return out, errors.New("exit status 100")
			}
			return "E: Unable to satisfy dependencies", errors.New("exit status 100")
		}
	}
	if f.failAll != "" && len(pins) > 1 {
		return f.failAll, errors.New("exit status 100")
	}
	return "", nil
}

func installFakeApt(t *testing.T, f *fakeApt) {
	t.Helper()
	orig := isoChrootFn
	t.Cleanup(func() { isoChrootFn = orig })
	isoChrootFn = f.run
}

func rootWithCdromSources(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "etc", "apt", "sources.list.d")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cdrom.sources"), []byte("Types: deb\nURIs: file:///cdrom\nSuites: resolute\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestCheckInstallablePassesWhenAptCanInstallEverything(t *testing.T) {
	f := &fakeApt{}
	installFakeApt(t, f)
	root := rootWithCdromSources(t)
	pins := []string{"linux-image-7.3-intel", "hello=2.10-5build1"}
	if err := checkInstallable(root, "resolute", pins); err != nil {
		t.Fatal(err)
	}
	if len(f.cmds) != 2 || !strings.HasSuffix(f.cmds[0], " update") ||
		!strings.Contains(f.cmds[1], "-s install 'linux-image-7.3-intel' 'hello=2.10-5build1'") {
		t.Fatalf("commands = %q; want an update, then one simulated install of every pin", f.cmds)
	}
	for _, want := range []string{"Dir::Etc::SourceList=/dev/null", "Dir::Etc::SourceParts=/etc/apt/ict-verify", "APT::Sandbox::User=root", "Debug::NoLocking=1"} {
		if !strings.Contains(f.cmds[1], want) {
			t.Errorf("the command lacks %q, so apt would not behave like the installer's pool-only step: %s", want, f.cmds[1])
		}
	}
	// apt is pointed at a copy of the layer's own cdrom.sources, which carries the new key.
	copied, err := os.ReadFile(filepath.Join(root, "etc", "apt", "ict-verify", "cdrom.sources"))
	if err != nil || !strings.Contains(string(copied), "Suites: resolute") {
		t.Fatalf("the apt source copy = %q, %v", copied, err)
	}
}

func TestCheckInstallableNamesThePackagesTheInstallerWouldStopAt(t *testing.T) {
	reason := "The following packages have unmet dependencies:\n libigfxcmrt7 : Depends: intel-media-va-driver (= 26.3.5) but it is not installable\nE: Unable to satisfy dependencies."
	f := &fakeApt{fail: map[string]string{"libigfxcmrt7=26.3.5-1ppa1~resolute2": reason}}
	installFakeApt(t, f)
	err := checkInstallable(rootWithCdromSources(t), "resolute", []string{"hello=2.10-5build1", "libigfxcmrt7=26.3.5-1ppa1~resolute2", "bison=3.8"})
	if err == nil {
		t.Fatal("a pin apt cannot install must fail the build")
	}
	msg := err.Error()
	for _, want := range []string{"libigfxcmrt7=26.3.5-1ppa1~resolute2", "intel-media-va-driver (= 26.3.5) but it is not installable", "offline"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the error lacks %q:\n%s", want, msg)
		}
	}
	for _, unwanted := range []string{"hello=2.10", "bison=3.8"} {
		if strings.Contains(msg, unwanted) {
			t.Errorf("the error names %q, which installs fine:\n%s", unwanted, msg)
		}
	}
}

func TestCheckInstallableReportsPackagesThatInstallAloneButNotTogether(t *testing.T) {
	f := &fakeApt{failAll: "E: Unable to correct problems, you have held broken packages.\n a : Conflicts: b"}
	installFakeApt(t, f)
	err := checkInstallable(rootWithCdromSources(t), "resolute", []string{"a=1", "b=1", "c=1"})
	if err == nil || !strings.Contains(err.Error(), "alone, but not together") || !strings.Contains(err.Error(), "Conflicts: b") {
		t.Fatalf("err = %v", err)
	}
}

func TestCheckInstallableReportsAnUnreadablePool(t *testing.T) {
	f := &fakeApt{update: errors.New("exit status 100")}
	installFakeApt(t, f)
	err := checkInstallable(rootWithCdromSources(t), "resolute", []string{"a=1"})
	if err == nil || !strings.Contains(err.Error(), "cannot read the pool") {
		t.Fatalf("err = %v", err)
	}
	if len(f.cmds) != 1 {
		t.Errorf("nothing may be simulated when the pool cannot be read: %q", f.cmds)
	}
}

// An ISO that ships no cdrom.sources (Ubuntu 24.04) has its installer write the
// pool's source without a Signed-By; the check must use that same source.
func TestCheckInstallableUsesTheInstallersSourceWhenTheLayerHasNone(t *testing.T) {
	installFakeApt(t, &fakeApt{})
	root := t.TempDir()
	if err := checkInstallable(root, "noble", []string{"a=1"}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, verifyAptDir, "installer.list"))
	if err != nil {
		t.Fatalf("the installer's source was not written: %v", err)
	}
	if string(got) != "deb [check-date=no] file:///cdrom noble main restricted\n" {
		t.Errorf("installer.list = %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, verifyAptDir, "cdrom.sources")); !os.IsNotExist(err) {
		t.Errorf("no cdrom.sources must be invented: %v", err)
	}
}

func TestCheckInstallableUsesTheLayersCdromSourcesWhenItHasOne(t *testing.T) {
	installFakeApt(t, &fakeApt{})
	root := rootWithCdromSources(t)
	if err := checkInstallable(root, "resolute", []string{"a=1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, verifyAptDir, "cdrom.sources")); err != nil {
		t.Errorf("the layer's cdrom.sources was not used: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, verifyAptDir, "installer.list")); !os.IsNotExist(err) {
		t.Errorf("the installer's source must not be added next to it: %v", err)
	}
}

func TestCheckInstallableCapsTheReportedPackages(t *testing.T) {
	fail := map[string]string{}
	var pins []string
	for _, n := range []string{"p1", "p2", "p3", "p4", "p5", "p6", "p7", "p8", "p9", "p10"} {
		pin := n + "=1"
		pins = append(pins, pin)
		fail[pin] = "E: broken " + n
	}
	installFakeApt(t, &fakeApt{fail: fail})
	err := checkInstallable(rootWithCdromSources(t), "resolute", pins)
	if err == nil || !strings.Contains(err.Error(), "and 2 more") {
		t.Fatalf("err = %v", err)
	}
}

func TestAptProblemLines(t *testing.T) {
	t.Parallel()
	out := "Reading package lists...\nThe following packages have unmet dependencies:\n x : Depends: y but it is not installable\nE: Unable to satisfy dependencies.\nnoise\n"
	got := aptProblemLines(out, 2)
	if len(got) != 2 || !strings.HasPrefix(got[0], "The following packages have unmet") {
		t.Fatalf("lines = %q", got)
	}
	if got := aptProblemLines("nothing useful\n", 3); len(got) != 1 || got[0] != "apt gave no reason" {
		t.Fatalf("lines = %q", got)
	}
}

func TestVerifyPoolMountsTheInstallersRootAndReleasesIt(t *testing.T) {
	r := newISOBuilderRig(t)
	poolVerifyFn = (*ISOBuilder).verifyPool
	f := &fakeApt{}
	installFakeApt(t, f)
	populate := isoMountFn
	isoMountFn = func(target, dir, flags string) error {
		if err := populate(target, dir, flags); err != nil {
			return err
		}
		if strings.HasSuffix(dir, "/verify/root") {
			src := filepath.Join(dir, isoCdromSourcesRel)
			if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
				return err
			}
			return os.WriteFile(src, []byte("Types: deb\nSuites: resolute\n"), 0o644)
		}
		return nil
	}
	b := r.b
	if err := b.Preprocess(); err != nil {
		t.Fatal(err)
	}
	layer := filepath.Join(b.stage, isoCasperDir, overlayLayerFile(b.session.stackBase, b.template.ISOLayerName()))
	if err := os.MkdirAll(filepath.Dir(layer), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layer, []byte("layer"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := len(r.mounts.mounts)
	if err := b.verifyPool(); err != nil {
		t.Fatal(err)
	}
	var verifyMounts []isoMountCall
	for _, m := range r.mounts.mounts[before:] {
		verifyMounts = append(verifyMounts, m)
	}
	var sawLayer, sawBind, sawTree bool
	for _, m := range verifyMounts {
		sawLayer = sawLayer || (m.target == layer && strings.Contains(m.flags, "squashfs"))
		sawBind = sawBind || (strings.HasSuffix(m.dir, "/verify/root/cdrom") && strings.Contains(m.flags, "bind"))
		sawTree = sawTree || strings.HasSuffix(m.dir, "/tree")
	}
	if !sawLayer || !sawBind || !sawTree {
		t.Fatalf("mounts = %+v; want the new layer, the merged tree, and the tree bound at /cdrom", verifyMounts)
	}
	for _, m := range b.session.mounted {
		if strings.Contains(m, "/verify/") {
			t.Errorf("the scratch mount %s was left mounted", m)
		}
	}
	if _, err := os.Stat(filepath.Join(b.session.dir, "verify")); !os.IsNotExist(err) {
		t.Errorf("the scratch directory was not removed: %v", err)
	}
	if b.session.treeMount == "" {
		t.Error("the merged tree must stay mounted for the ISO write")
	}
	// The ISO write reuses the one tree mount instead of mounting it again.
	trees := 0
	for _, m := range r.mounts.mounts {
		if strings.HasSuffix(m.dir, "/tree") {
			trees++
		}
	}
	if _, err := b.session.mountMergedTree(b.stage); err != nil {
		t.Fatal(err)
	}
	after := 0
	for _, m := range r.mounts.mounts {
		if strings.HasSuffix(m.dir, "/tree") {
			after++
		}
	}
	if after != trees {
		t.Errorf("the merged tree was mounted %d more time(s)", after-trees)
	}
}

func TestVerifyPoolFailureStopsTheBuildBeforeTheISOIsWritten(t *testing.T) {
	r := newISOBuilderRig(t)
	r.failAt = "verifyPool"
	b := r.b
	if err := b.Preprocess(); err != nil {
		t.Fatal(err)
	}
	if err := b.Build(); err != nil {
		t.Fatal(err)
	}
	err := b.Postprocess(nil)
	if err == nil || !strings.Contains(err.Error(), "verifyPool failed") {
		t.Fatalf("Postprocess = %v, want the pool check's failure", err)
	}
	for _, c := range r.calls {
		if c == "repack" {
			t.Error("the ISO was written although the pool check failed")
		}
	}
	if b.emittedArtifact != "" {
		t.Errorf("emitted %q", b.emittedArtifact)
	}
	if len(b.session.mounted) != 0 {
		t.Errorf("mounts left: %v", b.session.mounted)
	}
}
