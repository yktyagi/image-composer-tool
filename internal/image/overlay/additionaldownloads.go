package overlay

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/file"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/network"
)

// Seams, so the stage is unit-testable without a network or root.
var (
	additionalDownloadFn = network.DownloadVerified
	copyAdditionalDirFn  = file.CopyDir
)

// copyFlags keep the modes and replace a destination file instead of writing
// through it: a file that is already in the image may be a link, and its target
// could be a path of the host.
const copyFlags = "-p --remove-destination"

const (
	maxUnpackEntries  = 200000
	maxUnpackFileSize = int64(2) << 30
)

// copyAdditionalDownloads fetches the downloaded additionalFiles entries of one
// stage and places them in the root: a file at its final path, an unpacked archive
// in the directory at its final path. Every download is checked against its
// sha256 before anything is written into the root.
func copyAdditionalDownloads(template *config.ImageTemplate, rootMount, stage string) error {
	var entries []config.AdditionalFileInfo
	for _, f := range template.GetAdditionalFileDownloads() {
		if additionalFileStage(f) == stage {
			entries = append(entries, f)
		}
	}
	if len(entries) == 0 {
		return nil
	}
	work, err := os.MkdirTemp("", "ict-addfiles-*")
	if err != nil {
		return fmt.Errorf("create a temporary directory for downloads: %w", err)
	}
	defer os.RemoveAll(work)

	log.Infof("Overlay additional files: downloading %d %s file(s)", len(entries), stageLabel(stage))
	for i, f := range entries {
		if err := placeDownload(f, rootMount, filepath.Join(work, fmt.Sprintf("%d", i))); err != nil {
			return fmt.Errorf("overlay additional files: %s: %w", f.Final, err)
		}
	}
	return nil
}

// placeDownload fetches one entry into scratch and puts it in the root.
func placeDownload(f config.AdditionalFileInfo, rootMount, scratch string) error {
	dst, err := confinedChrootDest(rootMount, f.Final)
	if err != nil {
		return fmt.Errorf("unsafe destination: %w", err)
	}
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return err
	}
	d := f.Download
	spec, err := network.NewVerifiedDownload(d.URL, d.SHA256, d.TokenEnv, d.Headers, d.CACert)
	if err != nil {
		return err
	}
	name, err := network.FilenameFromURL(d.URL)
	if err != nil {
		return fmt.Errorf("the download URL: %w", err)
	}
	archive := filepath.Join(scratch, name)
	if err := additionalDownloadFn(spec, archive); err != nil {
		return err
	}
	if d.Unpack == nil {
		// The scratch file is private (0600); a file placed in the image is not.
		if err := os.Chmod(archive, 0o644); err != nil {
			return err
		}
		// Only now, with the download verified, is anything in the image touched.
		if err := replaceFinalSymlink(dst); err != nil {
			return err
		}
		return copyAdditionalFileFn(archive, dst, copyFlags, true)
	}
	if isSymlink(dst) {
		return fmt.Errorf("%s is a symlink; an archive is unpacked into a directory, not through a link", f.Final)
	}
	tree := filepath.Join(scratch, "tree")
	if err := unpackTar(archive, d.Unpack.Path, d.Unpack.StripComponents, tree); err != nil {
		return err
	}
	return copyAdditionalDirFn(tree, dst, copyFlags, true)
}

func isSymlink(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

// replaceFinalSymlink makes room for a file at dst. Ubuntu ships some files as links
// (the SOF firmware, for one); the new file replaces the link, as `install` does. The
// copy must never write through it: an absolute link target would name a path on the
// host, not in the image.
func replaceFinalSymlink(dst string) error {
	if !isSymlink(dst) {
		return nil
	}
	if err := os.Remove(dst); err != nil {
		return fmt.Errorf("replace the symlink %s: %w", dst, err)
	}
	return nil
}

// unpackTar extracts a .tar, .tar.gz or .tgz into dstDir. Only the member selected
// by member (everything when empty) is extracted, with stripComponents leading
// elements dropped from each name. Names are confined under dstDir, and only
// directories, regular files and symlinks that stay inside dstDir are accepted;
// anything else (devices, hard links, absolute or escaping links) fails the build.
// No entry is ever written through a symlink the archive created, and every link is
// resolved on disk at the end, so a chain of links cannot lead out of dstDir.
func unpackTar(archive, member string, stripComponents int, dstDir string) error {
	f, err := os.Open(archive)
	if err != nil {
		return fmt.Errorf("open the archive: %w", err)
	}
	defer f.Close()
	var r io.Reader = f
	if lower := strings.ToLower(archive); strings.HasSuffix(lower, ".gz") || strings.HasSuffix(lower, ".tgz") {
		gz, gerr := gzip.NewReader(f)
		if gerr != nil {
			return fmt.Errorf("read the archive: %w", gerr)
		}
		defer gz.Close()
		r = gz
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	u := &unpacker{dstDir: dstDir, member: member, strip: stripComponents, links: map[string]bool{}}
	tr := tar.NewReader(r)
	extracted := 0
	for n := 0; ; n++ {
		if n > maxUnpackEntries {
			return fmt.Errorf("the archive has more than %d entries", maxUnpackEntries)
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read the archive: %w", err)
		}
		ok, err := u.entry(tr, hdr)
		if err != nil {
			return err
		}
		if ok {
			extracted++
		}
	}
	if extracted == 0 {
		return fmt.Errorf("nothing in the archive matches unpack.path %q", member)
	}
	return u.checkLinks()
}

// unpacker holds the state of one extraction.
type unpacker struct {
	dstDir string
	member string
	strip  int
	// links are the paths of the symlinks created so far. The tree starts empty, so
	// they are the only links in it.
	links map[string]bool
}

// underLink reports whether p, or a directory above it inside dstDir, is a symlink
// the archive created. Writing there would follow the link.
func (u *unpacker) underLink(p string) bool {
	for d := p; d != u.dstDir && within(u.dstDir, d); d = filepath.Dir(d) {
		if u.links[d] {
			return true
		}
	}
	return false
}

// entry extracts one entry when it is selected, and reports whether it was.
func (u *unpacker) entry(tr *tar.Reader, hdr *tar.Header) (bool, error) {
	name := path.Clean(strings.TrimPrefix(hdr.Name, "./"))
	if name == "." || path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
		if name == "." {
			return false, nil
		}
		return false, fmt.Errorf("archive entry %q is outside the archive", hdr.Name)
	}
	if u.member != "" && name != u.member && !strings.HasPrefix(name, u.member+"/") {
		return false, nil
	}
	parts := strings.Split(name, "/")
	if len(parts) <= u.strip {
		return false, nil
	}
	rel := path.Join(parts[u.strip:]...)
	target := filepath.Join(u.dstDir, filepath.FromSlash(rel))
	if !within(u.dstDir, target) {
		return false, fmt.Errorf("archive entry %q escapes the destination", hdr.Name)
	}
	if u.underLink(filepath.Dir(target)) {
		return false, fmt.Errorf("archive entry %q would be written through a symlink of the archive", hdr.Name)
	}
	// A later entry replaces an earlier one; a link is replaced, never followed.
	if u.links[target] {
		if err := os.Remove(target); err != nil {
			return false, err
		}
		delete(u.links, target)
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
		return true, os.MkdirAll(target, 0o755)
	case tar.TypeReg:
		return true, writeUnpacked(tr, hdr, target)
	case tar.TypeSymlink:
		if err := writeUnpackedLink(hdr, target, u.dstDir); err != nil {
			return false, err
		}
		u.links[target] = true
		return true, nil
	default:
		return false, fmt.Errorf("archive entry %q has an unsupported type (only directories, files and links are allowed)", hdr.Name)
	}
}

// checkLinks resolves every symlink of the unpacked tree on disk and refuses one that
// leads out of the tree. The check at creation time is lexical; a chain such as
// a -> . and b -> a/.. looks harmless name by name but climbs out when resolved.
func (u *unpacker) checkLinks() error {
	realDst, err := filepath.EvalSymlinks(u.dstDir)
	if err != nil {
		return err
	}
	return filepath.WalkDir(u.dstDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink == 0 {
			return err
		}
		resolved, rerr := filepath.EvalSymlinks(p)
		if rerr != nil {
			// A link to something that is not in the archive (or a loop): nothing to
			// follow, and the lexical check already placed it inside the tree.
			return nil
		}
		if !within(realDst, resolved) {
			rel, _ := filepath.Rel(u.dstDir, p)
			return fmt.Errorf("archive link %q leads outside the unpacked directory", rel)
		}
		return nil
	})
}

func writeUnpacked(tr *tar.Reader, hdr *tar.Header, target string) error {
	if hdr.Size > maxUnpackFileSize {
		return fmt.Errorf("archive entry %q is larger than %d bytes", hdr.Name, maxUnpackFileSize)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if hdr.FileInfo().Mode()&0o111 != 0 {
		mode = 0o755
	}
	// A repeated name replaces the earlier file. O_EXCL makes the create refuse to
	// follow a symlink that is somehow already there.
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("replace %s: %w", target, err)
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return fmt.Errorf("create %s: %w", target, err)
	}
	if _, err := io.Copy(out, io.LimitReader(tr, maxUnpackFileSize)); err != nil {
		out.Close()
		return fmt.Errorf("extract %q: %w", hdr.Name, err)
	}
	return out.Close()
}

func writeUnpackedLink(hdr *tar.Header, target, dstDir string) error {
	if path.IsAbs(hdr.Linkname) || !within(dstDir, filepath.Join(filepath.Dir(target), filepath.FromSlash(hdr.Linkname))) {
		return fmt.Errorf("archive link %q points outside the unpacked directory", hdr.Name)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	_ = os.Remove(target)
	return os.Symlink(hdr.Linkname, target)
}

// within reports whether target is dir or below it.
func within(dir, target string) bool {
	rel, err := filepath.Rel(dir, target)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// confinedChrootDest returns the host path for the in-image path final, following
// the symlinks the image itself uses (on a merged-/usr Ubuntu, /lib is a link to
// usr/lib) but never leaving rootMount. A ".." in final that would climb out of the
// root is rejected. The final component is returned as it is, even when it is a
// symlink: the caller decides what to do with it and must not write through it.
func confinedChrootDest(rootMount, final string) (string, error) {
	if _, err := safeChrootDest(rootMount, final); err != nil {
		return "", err
	}
	parts := strings.Split(strings.Trim(path.Clean("/"+final), "/"), "/")
	for i := len(parts) - 1; i >= 0; i-- {
		host, err := resolveInRootDir(rootMount, "/"+strings.Join(parts[:i], "/"))
		if err != nil {
			continue
		}
		// The part of the path that did not resolve must hold no link either: a
		// dangling absolute link, for one, names a host path that root's mkdir and cp
		// would follow. The final component is left to the caller.
		cur := host
		for _, part := range parts[i : len(parts)-1] {
			cur = filepath.Join(cur, part)
			fi, lerr := os.Lstat(cur)
			if lerr != nil {
				break // not there yet: nothing below it to follow
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("%s: %s is a symlink that does not resolve inside the image", final, strings.TrimPrefix(cur, filepath.Clean(rootMount)))
			}
		}
		dst := filepath.Join(append([]string{host}, parts[i:]...)...)
		if !within(rootMount, dst) {
			return "", fmt.Errorf("%s resolves outside the image root", final)
		}
		return dst, nil
	}
	return "", fmt.Errorf("cannot resolve %s inside the image root", final)
}
