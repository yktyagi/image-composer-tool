package overlay

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-edge-platform/image-composer-tool/internal/utils/runctx"
)

type isoMountCall struct{ target, dir, flags string }

// fakeISOMounts replaces the mount seams. Mounting the ISO populates the mount
// point with a casper directory holding files, so the session can read the
// installer's catalog without root. failOn names a substring of a mount target whose mount
// fails (matched against the mount target).
type fakeISOMounts struct {
	files    map[string][]byte // casper file name -> content
	mounts   []isoMountCall
	unmounts []string
	failOn   string
	failUmnt string
}

func installFakeISOMounts(t *testing.T, f *fakeISOMounts) {
	t.Helper()
	origMount, origUmount := isoMountFn, isoUmountFn
	t.Cleanup(func() { isoMountFn, isoUmountFn = origMount, origUmount })
	isoMountFn = func(target, dir, flags string) error {
		if f.failOn != "" && strings.Contains(target, f.failOn) {
			return errors.New("mount refused")
		}
		if strings.Contains(flags, "iso9660") {
			casper := filepath.Join(dir, isoCasperDir)
			if err := os.MkdirAll(casper, 0o700); err != nil {
				return err
			}
			for name, content := range f.files {
				if err := os.WriteFile(filepath.Join(casper, name), content, 0o600); err != nil {
					return err
				}
			}
		}
		f.mounts = append(f.mounts, isoMountCall{target, dir, flags})
		return nil
	}
	isoUmountFn = func(dir string) error {
		if f.failUmnt != "" && strings.HasSuffix(dir, f.failUmnt) {
			return errors.New("target is busy")
		}
		f.unmounts = append(f.unmounts, dir)
		return nil
	}
}

func desktopISOFiles(t *testing.T) map[string][]byte {
	t.Helper()
	catalog, err := os.ReadFile(filepath.Join("testdata", "iso", "desktop-install-sources.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return map[string][]byte{
		"install-sources.yaml": catalog,
		"minimal.squashfs":     nil,
		"minimal.en.squashfs":  nil,
	}
}

// A template can build on a source other than the ISO's default one.
func TestISOSessionBuildsOnTheSourceTheTemplateNames(t *testing.T) {
	files := desktopISOFiles(t)
	for _, l := range []string{"minimal.standard", "minimal.standard.en"} {
		files[l+".squashfs"] = nil
	}
	f := &fakeISOMounts{files: files}
	installFakeISOMounts(t, f)
	s := newISOSession(t.TempDir())
	s.wantSource = "ubuntu-desktop"

	if err := s.open("/data/ubuntu.iso"); err != nil {
		t.Fatal(err)
	}
	if s.source.ID != "ubuntu-desktop" || s.stackBase != "minimal.standard.en" {
		t.Fatalf("source %q, stack base %q; want the full desktop's standard variation on its English layer", s.source.ID, s.stackBase)
	}
	if len(s.layers) != 3 || s.layers[0] != "minimal.squashfs" || s.layers[2] != "minimal.standard.en.squashfs" {
		t.Fatalf("layers = %v", s.layers)
	}
	_ = s.teardown()
}

func TestISOSessionRefusesAnUnknownSource(t *testing.T) {
	f := &fakeISOMounts{files: desktopISOFiles(t)}
	installFakeISOMounts(t, f)
	s := newISOSession(t.TempDir())
	s.wantSource = "nope"
	err := s.open("/data/ubuntu.iso")
	if err == nil || !strings.Contains(err.Error(), "ubuntu-desktop-minimal") {
		t.Fatalf("err = %v; it must name the sources the ISO offers", err)
	}
	if len(f.mounts) != len(f.unmounts) {
		t.Errorf("a failed open left mounts behind: %d mounts, %d unmounts", len(f.mounts), len(f.unmounts))
	}
}

func TestISOSessionOpenMountsStackAndTearsDownInReverse(t *testing.T) {
	f := &fakeISOMounts{files: desktopISOFiles(t)}
	installFakeISOMounts(t, f)
	s := newISOSession(t.TempDir())

	if err := s.open("/data/ubuntu.iso"); err != nil {
		t.Fatal(err)
	}
	if s.stackBase != "minimal.en" || len(s.layers) != 2 || s.layers[1] != "minimal.en.squashfs" {
		t.Fatalf("stack = %q %v", s.stackBase, s.layers)
	}
	if len(f.mounts) != 4 {
		t.Fatalf("%d mounts, want the ISO, two layers and the overlay: %+v", len(f.mounts), f.mounts)
	}
	if f.mounts[0].target != "/data/ubuntu.iso" || !strings.Contains(f.mounts[0].flags, "ro") {
		t.Errorf("the ISO must be mounted read-only: %+v", f.mounts[0])
	}
	if !strings.HasSuffix(f.mounts[1].target, "casper/minimal.squashfs") || !strings.Contains(f.mounts[1].flags, "squashfs") {
		t.Errorf("first layer mount = %+v", f.mounts[1])
	}
	overlay := f.mounts[3]
	if overlay.dir != s.rootMount || !strings.Contains(overlay.flags, "upperdir="+s.upperDir) ||
		!strings.Contains(overlay.flags, "workdir="+s.overlayWD) {
		t.Errorf("overlay mount = %+v", overlay)
	}
	top, bottom := s.layerMountDir(1), s.layerMountDir(0)
	if !strings.Contains(overlay.flags, "lowerdir="+top+":"+bottom+",") {
		t.Errorf("overlay flags %q must list the highest layer first (%s before %s)", overlay.flags, top, bottom)
	}

	if err := s.teardown(); err != nil {
		t.Fatal(err)
	}
	want := []string{s.rootMount, s.layerMountDir(1), s.layerMountDir(0), s.isoMount}
	if strings.Join(f.unmounts, "|") != strings.Join(want, "|") {
		t.Fatalf("unmount order = %v, want %v", f.unmounts, want)
	}
	if err := s.teardown(); err != nil || len(f.unmounts) != 4 {
		t.Fatalf("a second teardown must be a no-op, got %v and %d unmounts", err, len(f.unmounts))
	}
}

func TestISOSessionOpenUnwindsOnFailure(t *testing.T) {
	f := &fakeISOMounts{files: desktopISOFiles(t), failOn: "minimal.en.squashfs"}
	installFakeISOMounts(t, f)
	s := newISOSession(t.TempDir())

	err := s.open("/data/ubuntu.iso")
	if err == nil || !strings.Contains(err.Error(), "mount layer minimal.en.squashfs") {
		t.Fatalf("err = %v, want the failing layer named", err)
	}
	if len(f.unmounts) != 2 {
		t.Fatalf("unmounts = %v, want the ISO and the first layer released", f.unmounts)
	}
	if len(s.mounted) != 0 {
		t.Fatalf("mounted = %v, want none left", s.mounted)
	}
}

func TestISOSessionOpenRejectsAnISOWithoutACatalog(t *testing.T) {
	f := &fakeISOMounts{files: map[string][]byte{"vmlinuz": nil}}
	installFakeISOMounts(t, f)
	s := newISOSession(t.TempDir())

	err := s.open("/data/other.iso")
	if err == nil || !strings.Contains(err.Error(), "not an Ubuntu installer ISO") {
		t.Fatalf("err = %v", err)
	}
	if len(f.unmounts) != 1 {
		t.Fatalf("the ISO must be unmounted again, got %v", f.unmounts)
	}
}

func TestISOSessionOpenRejectsAMissingLayer(t *testing.T) {
	files := desktopISOFiles(t)
	delete(files, "minimal.squashfs")
	f := &fakeISOMounts{files: files}
	installFakeISOMounts(t, f)
	s := newISOSession(t.TempDir())

	err := s.open("/data/ubuntu.iso")
	if err == nil || !strings.Contains(err.Error(), "minimal.squashfs") {
		t.Fatalf("err = %v, want the missing layer named", err)
	}
}

func TestISOSessionRejectsWorkDirsTheOverlayCannotTake(t *testing.T) {
	f := &fakeISOMounts{files: desktopISOFiles(t)}
	installFakeISOMounts(t, f)
	s := newISOSession(filepath.Join(t.TempDir(), "a,b"))

	err := s.open("/data/ubuntu.iso")
	if err == nil || !strings.Contains(err.Error(), "work directory") {
		t.Fatalf("err = %v", err)
	}
	for _, m := range f.mounts {
		if strings.Contains(m.flags, "overlay") {
			t.Fatalf("the overlay must not be mounted with a corrupt option string: %+v", m)
		}
	}
}

func TestISOSessionTeardownRetriesAFailedUnmount(t *testing.T) {
	f := &fakeISOMounts{files: desktopISOFiles(t)}
	installFakeISOMounts(t, f)
	s := newISOSession(t.TempDir())
	if err := s.open("/data/ubuntu.iso"); err != nil {
		t.Fatal(err)
	}

	f.failUmnt = "/root"
	err := s.teardown()
	if err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("err = %v, want the unmount failure reported", err)
	}
	if len(s.mounted) != 1 || s.mounted[0] != s.rootMount {
		t.Fatalf("mounted = %v, want only the busy overlay kept", s.mounted)
	}

	f.failUmnt = ""
	if err := s.teardown(); err != nil || len(s.mounted) != 0 {
		t.Fatalf("retry = %v, mounted = %v", err, s.mounted)
	}
}

func TestISOSessionIsUnmountedByTheCancelHandler(t *testing.T) {
	// Not parallel: it binds the process-wide cleanup coordinator.
	c := runctx.New()
	runctx.Set(c)
	t.Cleanup(runctx.Clear)
	f := &fakeISOMounts{files: desktopISOFiles(t)}
	installFakeISOMounts(t, f)
	s := newISOSession(t.TempDir())
	if err := s.open("/data/ubuntu.iso"); err != nil {
		t.Fatal(err)
	}
	if c.Len() != 1 {
		t.Fatalf("%d cleanup(s) registered, want one for the whole session", c.Len())
	}
	// A signal arrives mid-build: the coordinator runs, and the normal path never does.
	if residual := c.Run(context.Background()); len(residual) != 0 {
		t.Fatalf("cleanup failed: %v", residual)
	}
	want := []string{s.rootMount, s.layerMountDir(1), s.layerMountDir(0), s.isoMount}
	if strings.Join(f.unmounts, "|") != strings.Join(want, "|") {
		t.Fatalf("the cancel handler unmounted %v, want %v", f.unmounts, want)
	}
}

func TestISOSessionTeardownRemovesItsCancelRegistration(t *testing.T) {
	c := runctx.New()
	runctx.Set(c)
	t.Cleanup(runctx.Clear)
	f := &fakeISOMounts{files: desktopISOFiles(t)}
	installFakeISOMounts(t, f)
	s := newISOSession(t.TempDir())
	if err := s.open("/data/ubuntu.iso"); err != nil {
		t.Fatal(err)
	}
	if err := s.teardown(); err != nil {
		t.Fatal(err)
	}
	if c.Len() != 0 {
		t.Errorf("%d cleanup(s) still registered after a clean teardown", c.Len())
	}
	// A failed unmount keeps the registration, so the cancel handler can still retry.
	f2 := &fakeISOMounts{files: desktopISOFiles(t), failUmnt: "/iso"}
	installFakeISOMounts(t, f2)
	s2 := newISOSession(t.TempDir())
	if err := s2.open("/data/ubuntu.iso"); err != nil {
		t.Fatal(err)
	}
	if err := s2.teardown(); err == nil {
		t.Fatal("the busy unmount must be reported")
	}
	if c.Len() != 1 {
		t.Errorf("a session with a mount left must stay registered, have %d", c.Len())
	}
}
