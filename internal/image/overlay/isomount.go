package overlay

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/open-edge-platform/image-composer-tool/internal/utils/mount"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/runctx"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/shell"
)

// An installer ISO is opened for overlay without extracting it: the ISO is mounted
// read-only, each squashfs layer of the installer's root filesystem stack is
// mounted read-only from it, and an overlayfs on top of the stack gives the rest of
// the overlay pipeline an ordinary writable root to inspect, resolve against and
// chroot into. Everything the pipeline writes lands in the overlay's upper
// directory, which becomes the delta layer (see isolayer.go).

const isoCasperDir = "casper"

// Mount seams, so the session lifecycle is unit-testable without root.
var (
	isoMountFn  = mount.MountPath
	isoUmountFn = mount.UmountPath
)

// checkOverlayDirs refuses a directory whose name the overlayfs mount options cannot carry.
func checkOverlayDirs(dirs ...string) error {
	for _, d := range dirs {
		if !overlayOptionPathPattern.MatchString(d) {
			return fmt.Errorf("work directory %q contains characters the overlay mount cannot take; use a work directory made of letters, digits and . _ / -", d)
		}
	}
	return nil
}

// overlayOptionPathPattern limits the directories that go into the overlayfs
// option string. The option separators (",", ":") and whitespace would corrupt it,
// and the mount helper validates the option string against a strict allowlist.
var overlayOptionPathPattern = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

// isoSession is an installer ISO opened for overlay.
type isoSession struct {
	dir string // per-build workspace

	// wantSource is the id of the installer source the overlay is built on; empty
	// means the ISO's default source.
	wantSource string

	isoPath   string
	isoMount  string
	upperDir  string
	rootMount string // the overlay root every later stage works on
	overlayWD string

	catalog   *installSources
	source    *isoSource // the installer's default source the overlay extends
	stackBase string     // layer name, without extension, whose dotted prefixes are the stack
	layers    []string   // layer files of the stack, lowest first

	mu         sync.Mutex // guards mounted, treeMount and unregister: the cancel handler unmounts too
	mounted    []string   // mount points in mount order
	treeMount  string     // the merged ISO tree, once mounted
	unregister func()     // removes the cancel-time cleanup registration
}

func newISOSession(dir string) *isoSession {
	return &isoSession{
		dir:       dir,
		isoMount:  filepath.Join(dir, "iso"),
		upperDir:  filepath.Join(dir, "upper"),
		rootMount: filepath.Join(dir, "root"),
		overlayWD: filepath.Join(dir, "work"),
	}
}

func (s *isoSession) layerMountDir(i int) string {
	return filepath.Join(s.dir, "layers", fmt.Sprintf("%02d", i))
}

func (s *isoSession) casperPath(file string) string {
	return filepath.Join(s.isoMount, isoCasperDir, file)
}

// open mounts the ISO at isoPath, selects the installer's default source, and
// stacks its layers into the overlay root. On failure nothing is left mounted.
func (s *isoSession) open(isoPath string) (err error) {
	s.isoPath = isoPath
	defer func() {
		if err != nil {
			if terr := s.teardown(); terr != nil {
				log.Warnf("ISO overlay: cleanup after a failed open: %v", terr)
			}
		}
	}()
	if err = s.mountPoint(isoPath, s.isoMount, "-t iso9660 -o loop,ro"); err != nil {
		return fmt.Errorf("mount the baseline ISO: %w", err)
	}
	if err = s.selectStack(); err != nil {
		return err
	}
	return s.mountStack()
}

// selectStack reads the installer's source catalog and resolves the layer stack of
// the source the overlay is built on: the template's, or the ISO's default.
func (s *isoSession) selectStack() error {
	data, err := os.ReadFile(s.casperPath("install-sources.yaml"))
	if err != nil {
		return fmt.Errorf("the baseline is not an Ubuntu installer ISO (no %s/install-sources.yaml): %w", isoCasperDir, err)
	}
	if s.catalog, err = parseInstallSources(data); err != nil {
		return err
	}
	if s.source, err = s.catalog.selectSource(s.wantSource); err != nil {
		return err
	}
	exists := func(file string) bool {
		_, statErr := os.Stat(s.casperPath(file))
		return statErr == nil
	}
	if s.stackBase, err = s.source.stackBase(exists); err != nil {
		return err
	}
	s.layers = layerStack(s.stackBase)
	for _, f := range s.layers {
		if !exists(f) {
			return fmt.Errorf("installer source %q needs layer %s, which is not on the ISO", s.source.ID, f)
		}
	}
	return nil
}

// mountStack mounts each layer read-only and the overlay root on top of them.
func (s *isoSession) mountStack() error {
	lowers, err := s.mountLayers(s.layerMountDir)
	if err != nil {
		return err
	}
	return s.mountOverlay(lowers, s.upperDir, s.overlayWD, s.rootMount)
}

// mountLayers mounts each layer of the installer's stack read-only, layer i at
// dirOf(i), and returns the mount points highest layer first, the order overlayfs
// wants.
func (s *isoSession) mountLayers(dirOf func(int) string) ([]string, error) {
	lowers := make([]string, len(s.layers))
	for i, f := range s.layers {
		dir := dirOf(i)
		if err := s.mountPoint(s.casperPath(f), dir, "-t squashfs -o loop,ro"); err != nil {
			return nil, fmt.Errorf("mount layer %s: %w", f, err)
		}
		lowers[len(lowers)-1-i] = dir
	}
	return lowers, nil
}

// mountOverlay mounts an overlayfs of lowers (highest first) at root, with its own
// upper and work directories.
func (s *isoSession) mountOverlay(lowers []string, upper, work, root string) error {
	if err := checkOverlayDirs(append([]string{upper, work, root}, lowers...)...); err != nil {
		return err
	}
	for _, d := range []string{upper, work} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", d, err)
		}
	}
	opts := fmt.Sprintf("-t overlay -o lowerdir=%s,upperdir=%s,workdir=%s",
		strings.Join(lowers, ":"), upper, work)
	if err := s.mountPoint("overlay", root, opts); err != nil {
		return fmt.Errorf("mount the overlay root: %w", err)
	}
	return nil
}

// mountPoint creates dir, mounts target on it, and records it for teardown.
func (s *isoSession) mountPoint(target, dir, flags string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	if err := isoMountFn(target, dir, flags); err != nil {
		return err
	}
	s.mu.Lock()
	s.mounted = append(s.mounted, dir)
	s.mu.Unlock()
	s.registerCleanup()
	return nil
}

// registerCleanup has the build's cancel handler unmount this session, as it does
// for the chroot mounts: after a Ctrl-C the normal cleanup path may never run, or
// run with a dead context in which every command fails at once.
func (s *isoSession) registerCleanup() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unregister != nil {
		return
	}
	c := runctx.Get()
	if c == nil {
		return
	}
	s.unregister = c.Register("iso-session:"+s.dir, func(ctx context.Context) error {
		// Run the unmounts under the cleanup's own context, not the cancelled one.
		restoreShell := shell.SetContext(ctx)
		defer restoreShell()
		restoreRun := runctx.SetContext(ctx)
		defer restoreRun()
		return s.teardown()
	})
}

// teardown unmounts everything in reverse order. A mount that fails to unmount is
// kept so a later call retries it, and every failure is reported.
func (s *isoSession) teardown() error {
	err := s.unmountFrom(0)
	if err == nil {
		s.mu.Lock()
		if s.unregister != nil {
			s.unregister()
			s.unregister = nil
		}
		s.mu.Unlock()
	}
	return err
}

// releaseRoot unmounts the layers and the overlay root but keeps the ISO mounted,
// so the overlay's upper directory can be read while nothing writes to it.
func (s *isoSession) releaseRoot() error { return s.unmountFrom(1) }

// unmountFrom unmounts, in reverse order, every mount made after the first n.
func (s *isoSession) unmountFrom(n int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n > len(s.mounted) {
		n = len(s.mounted)
	}
	var errs []error
	var remaining []string
	for i := len(s.mounted) - 1; i >= n; i-- {
		if err := isoUmountFn(s.mounted[i]); err != nil {
			errs = append(errs, err)
			remaining = append([]string{s.mounted[i]}, remaining...)
		}
	}
	s.mounted = append(s.mounted[:n:n], remaining...)
	if s.treeMount != "" && !slices.Contains(s.mounted, s.treeMount) {
		s.treeMount = ""
	}
	return errors.Join(errs...)
}

// mountMergedTree mounts a read-only view of the ISO's files with the files in
// stage laid over them, which is the tree the new ISO is built from. It returns the
// mount point, and the same one if it is already mounted: the pool check and the
// ISO write use one view, and stage must not change while it is mounted.
func (s *isoSession) mountMergedTree(stage string) (string, error) {
	s.mu.Lock()
	existing := s.treeMount
	s.mu.Unlock()
	if existing != "" {
		return existing, nil
	}
	dir := filepath.Join(s.dir, "tree")
	if err := checkOverlayDirs(stage, s.isoMount, dir); err != nil {
		return "", err
	}
	opts := fmt.Sprintf("-t overlay -o lowerdir=%s:%s", stage, s.isoMount)
	if err := s.mountPoint("overlay", dir, opts); err != nil {
		return "", fmt.Errorf("mount the merged ISO tree: %w", err)
	}
	s.mu.Lock()
	s.treeMount = dir
	s.mu.Unlock()
	return dir, nil
}

// mountScratchRoot mounts what the installer will unpack, the ISO's layers with
// newLayer on top, as a throwaway root with cdrom bound at /cdrom, so the pool can be
// tried the way the installer will use it. Whatever is written there is discarded.
// release unmounts it and removes it.
func (s *isoSession) mountScratchRoot(newLayer, cdrom string) (root string, release func() error, err error) {
	base := filepath.Join(s.dir, "verify")
	s.mu.Lock()
	keep := len(s.mounted)
	s.mu.Unlock()
	release = func() error {
		if uerr := s.unmountFrom(keep); uerr != nil {
			return uerr
		}
		return os.RemoveAll(base)
	}
	defer func() {
		if err != nil {
			if rerr := release(); rerr != nil {
				log.Warnf("ISO overlay: cleanup after a failed pool check: %v", rerr)
			}
		}
	}()
	top := filepath.Join(base, "new")
	if err = s.mountPoint(newLayer, top, "-t squashfs -o loop,ro"); err != nil {
		return "", nil, fmt.Errorf("mount the overlay layer: %w", err)
	}
	lowers, err := s.mountLayers(func(i int) string { return filepath.Join(base, "layers", fmt.Sprintf("%02d", i)) })
	if err != nil {
		return "", nil, err
	}
	root = filepath.Join(base, "root")
	if err = s.mountOverlay(append([]string{top}, lowers...), filepath.Join(base, "upper"), filepath.Join(base, "work"), root); err != nil {
		return "", nil, err
	}
	if err = s.mountPoint(cdrom, filepath.Join(root, "cdrom"), "-o bind,ro"); err != nil {
		return "", nil, fmt.Errorf("bind the ISO tree at /cdrom: %w", err)
	}
	return root, release, nil
}
