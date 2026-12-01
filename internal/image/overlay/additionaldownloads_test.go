package overlay

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/network"
)

type tarEntry struct {
	name, body, link string
	typ              byte
}

func makeTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		hdr := &tar.Header{Name: e.name, Typeflag: typ, Mode: 0o644, Linkname: e.link}
		if typ == tar.TypeDir {
			hdr.Mode = 0o755
		}
		if typ == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeArchive(t *testing.T, entries []tarEntry) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a.tar.gz")
	if err := os.WriteFile(p, makeTarGz(t, entries), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

var ucmArchive = []tarEntry{
	{name: "alsa-ucm-conf-1.2/", typ: tar.TypeDir},
	{name: "alsa-ucm-conf-1.2/README", body: "readme"},
	{name: "alsa-ucm-conf-1.2/ucm2/", typ: tar.TypeDir},
	{name: "alsa-ucm-conf-1.2/ucm2/nvl/nvl.conf", body: "conf"},
	{name: "alsa-ucm-conf-1.2/ucm2/nvl/alias.conf", typ: tar.TypeSymlink, link: "nvl.conf"},
}

func TestUnpackTarSelectsAMemberAndStripsComponents(t *testing.T) {
	t.Parallel()
	dst := filepath.Join(t.TempDir(), "out")
	if err := unpackTar(writeArchive(t, ucmArchive), "alsa-ucm-conf-1.2/ucm2", 1, dst); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dst, "ucm2", "nvl", "nvl.conf")); err != nil || string(data) != "conf" {
		t.Errorf("nvl.conf = %q, %v", data, err)
	}
	if link, err := os.Readlink(filepath.Join(dst, "ucm2", "nvl", "alias.conf")); err != nil || link != "nvl.conf" {
		t.Errorf("symlink = %q, %v", link, err)
	}
	if _, err := os.Stat(filepath.Join(dst, "README")); !os.IsNotExist(err) {
		t.Errorf("a member outside unpack.path must not be extracted: %v", err)
	}
}

func TestUnpackTarWholeArchive(t *testing.T) {
	t.Parallel()
	dst := filepath.Join(t.TempDir(), "out")
	if err := unpackTar(writeArchive(t, ucmArchive), "", 0, dst); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, "alsa-ucm-conf-1.2", "README")); err != nil {
		t.Errorf("README: %v", err)
	}
}

func TestUnpackTarRejectsUnsafeArchives(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		entries []tarEntry
		want    string
	}{
		{"parent traversal", []tarEntry{{name: "../evil", body: "x"}}, "outside the archive"},
		{"absolute path", []tarEntry{{name: "/etc/evil", body: "x"}}, "outside the archive"},
		{"absolute link", []tarEntry{{name: "d/l", typ: tar.TypeSymlink, link: "/etc/passwd"}}, "points outside"},
		{"escaping link", []tarEntry{{name: "d/l", typ: tar.TypeSymlink, link: "../../../etc/passwd"}}, "points outside"},
		{"hard link", []tarEntry{{name: "d/h", typ: tar.TypeLink, link: "d/x"}}, "unsupported type"},
		{"device", []tarEntry{{name: "d/dev", typ: tar.TypeChar}}, "unsupported type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := unpackTar(writeArchive(t, tt.entries), "", 0, filepath.Join(t.TempDir(), "out"))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

func findFile(t *testing.T, root, name string) bool {
	t.Helper()
	found := false
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Name() == name {
			found = true
		}
		return nil
	})
	return found
}

func TestUnpackTarRefusesChainedLinkEscapes(t *testing.T) {
	t.Parallel()
	link := func(name, to string) tarEntry { return tarEntry{name: name, typ: tar.TypeSymlink, link: to} }
	tests := []struct {
		name    string
		entries []tarEntry
		want    string
	}{
		{"file written through a link chain", []tarEntry{
			link("a", "."), link("b1", "a/.."), link("b2", "b1/.."), link("b3", "b2/.."), link("b4", "b3/.."),
			{name: "b4/ict-evil", body: "x"},
		}, "through a symlink"},
		{"deep link written through an earlier link", []tarEntry{
			link("a/b", "."), link("a/b/b/b/b/c", "../../../../.."), {name: "a/c/ict-evil", body: "x"},
		}, "through a symlink"},
		{"a chain of links that climbs out when resolved", []tarEntry{
			link("a", "."), link("b1", "a/.."), link("b2", "b1/.."),
		}, "leads outside"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			dst := filepath.Join(root, "x", "y", "out")
			err := unpackTar(writeArchive(t, tt.entries), "", 0, dst)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.want)
			}
			if findFile(t, root, "ict-evil") {
				t.Error("a file was written outside the unpack directory")
			}
		})
	}
}

func TestUnpackTarReplacesALinkInsteadOfFollowingIt(t *testing.T) {
	t.Parallel()
	dst := filepath.Join(t.TempDir(), "out")
	entries := []tarEntry{
		{name: "f", typ: tar.TypeSymlink, link: "g"},
		{name: "f", body: "data"},
		{name: "d", typ: tar.TypeSymlink, link: "f"},
		{name: "d", typ: tar.TypeDir},
	}
	if err := unpackTar(writeArchive(t, entries), "", 0, dst); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(filepath.Join(dst, "f")); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("f must be the regular file that replaced the link: %v %v", fi, err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "g")); !os.IsNotExist(err) {
		t.Errorf("the write followed the link and created g: %v", err)
	}
	if fi, err := os.Lstat(filepath.Join(dst, "d")); err != nil || !fi.IsDir() {
		t.Errorf("d must be the directory that replaced the link: %v %v", fi, err)
	}
}

func TestUnpackTarFailsWhenNothingMatches(t *testing.T) {
	t.Parallel()
	err := unpackTar(writeArchive(t, ucmArchive), "no/such/dir", 0, filepath.Join(t.TempDir(), "out"))
	if err == nil || !strings.Contains(err.Error(), "nothing in the archive") {
		t.Fatalf("err = %v", err)
	}
}

func downloadTemplate(entries ...config.AdditionalFileInfo) *config.ImageTemplate {
	return &config.ImageTemplate{SystemConfig: config.SystemConfig{AdditionalFiles: entries}}
}

func installDownloadSeams(t *testing.T, content map[string][]byte) (*[]network.VerifiedDownload, *[][2]string) {
	t.Helper()
	origDl, origFile, origDir := additionalDownloadFn, copyAdditionalFileFn, copyAdditionalDirFn
	t.Cleanup(func() { additionalDownloadFn, copyAdditionalFileFn, copyAdditionalDirFn = origDl, origFile, origDir })
	var specs []network.VerifiedDownload
	var copies [][2]string
	additionalDownloadFn = func(d network.VerifiedDownload, dst string) error {
		specs = append(specs, d)
		data, ok := content[filepath.Base(dst)]
		if !ok {
			return errors.New("no such download")
		}
		return os.WriteFile(dst, data, 0o600)
	}
	copyAdditionalFileFn = func(src, dst, _ string, _ bool) error {
		if fi, err := os.Stat(src); err != nil || fi.Mode().Perm() != 0o644 {
			return errors.New("a downloaded file must be placed with mode 0644")
		}
		copies = append(copies, [2]string{"file", dst})
		return nil
	}
	copyAdditionalDirFn = func(src, dst, _ string, _ bool) error {
		if _, err := os.Stat(filepath.Join(src, "ucm2", "nvl", "nvl.conf")); err != nil {
			return err
		}
		copies = append(copies, [2]string{"dir", dst})
		return nil
	}
	return &specs, &copies
}

func TestRunOverlayAdditionalFilesPlacesDownloads(t *testing.T) {
	t.Setenv("ICT_TEST_GALAXY", "tok")
	specs, copies := installDownloadSeams(t, map[string][]byte{
		"sof.tplg":   []byte("topology"),
		"ucm.tar.gz": makeTarGz(t, ucmArchive),
		"early.tplg": []byte("e"),
	})
	root := t.TempDir()
	sha := strings.Repeat("a", 64)
	tmpl := downloadTemplate(
		config.AdditionalFileInfo{Final: "/lib/firmware/sof.tplg", Download: &config.AdditionalFileDownload{
			PackageDownload: config.PackageDownload{URL: "https://x.example.com/p/sof.tplg?ref=1", SHA256: sha, TokenEnv: "ICT_TEST_GALAXY"}}},
		config.AdditionalFileInfo{Final: "/usr/share/alsa", Download: &config.AdditionalFileDownload{
			PackageDownload: config.PackageDownload{URL: "https://x.example.com/ucm.tar.gz", SHA256: sha},
			Unpack:          &config.ArchiveUnpack{Path: "alsa-ucm-conf-1.2/ucm2", StripComponents: 1}}},
		config.AdditionalFileInfo{Final: "/etc/early.tplg", Stage: config.AdditionalFileStagePreInitramfs, Download: &config.AdditionalFileDownload{
			PackageDownload: config.PackageDownload{URL: "https://x.example.com/early.tplg", SHA256: sha}}},
	)

	if err := RunOverlayAdditionalFiles(tmpl, root, config.AdditionalFileStageDefault); err != nil {
		t.Fatal(err)
	}
	if len(*copies) != 2 || (*copies)[0] != [2]string{"file", filepath.Join(root, "lib/firmware/sof.tplg")} ||
		(*copies)[1] != [2]string{"dir", filepath.Join(root, "usr/share/alsa")} {
		t.Fatalf("copies = %v", *copies)
	}
	if (*specs)[0].Token != "tok" || len(*specs) != 2 {
		t.Errorf("specs = %+v", *specs)
	}
	if err := RunOverlayAdditionalFiles(tmpl, root, config.AdditionalFileStagePreInitramfs); err != nil {
		t.Fatal(err)
	}
	if len(*copies) != 3 {
		t.Errorf("the pre-initramfs download was not placed: %v", *copies)
	}
}

func TestRunOverlayAdditionalFilesDownloadFailureNamesTheEntry(t *testing.T) {
	installDownloadSeams(t, map[string][]byte{})
	tmpl := downloadTemplate(config.AdditionalFileInfo{Final: "/etc/x", Download: &config.AdditionalFileDownload{
		PackageDownload: config.PackageDownload{URL: "https://x.example.com/x", SHA256: strings.Repeat("a", 64)}}})
	err := RunOverlayAdditionalFiles(tmpl, t.TempDir(), config.AdditionalFileStageDefault)
	if err == nil || !strings.Contains(err.Error(), "/etc/x") {
		t.Fatalf("err = %v, want the entry's final path in it", err)
	}
}

func TestRunOverlayAdditionalFilesRejectsAnUnsafeDownloadDestination(t *testing.T) {
	installDownloadSeams(t, map[string][]byte{"x": []byte("x")})
	tmpl := downloadTemplate(config.AdditionalFileInfo{Final: "/../../etc/x", Download: &config.AdditionalFileDownload{
		PackageDownload: config.PackageDownload{URL: "https://x.example.com/x", SHA256: strings.Repeat("a", 64)}}})
	if err := RunOverlayAdditionalFiles(tmpl, t.TempDir(), config.AdditionalFileStageDefault); err == nil {
		t.Fatal("a destination that escapes the root must be rejected")
	}
}

func TestConfinedChrootDestFollowsInImageSymlinks(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "usr", "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("usr/lib", filepath.Join(root, "lib")); err != nil {
		t.Fatal(err)
	}
	got, err := confinedChrootDest(root, "/lib/firmware/intel/x.tplg")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "usr", "lib", "firmware", "intel", "x.tplg"); got != want {
		t.Errorf("dest = %q, want %q", got, want)
	}
}

func TestConfinedChrootDestRefusesEscapes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "evil")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "real"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	// An absolute link is re-rooted at the image root. When that target is not in the
	// image the link dangles there, but the host would follow it to a real directory:
	// the destination must be refused, not returned unresolved.
	if got, err := confinedChrootDest(root, "/evil/x"); err == nil {
		t.Errorf("a dangling link to a host directory was accepted: %q", got)
	}
	if got, err := confinedChrootDest(root, "/evil/sub/dir/x"); err == nil {
		t.Errorf("a dangling link above missing directories was accepted: %q", got)
	}
	// The final component is returned as it is, never followed: the caller replaces it.
	if got, err := confinedChrootDest(root, "/link"); err != nil || got != filepath.Join(root, "link") {
		t.Errorf("a final symlink must come back unresolved, got %q, %v", got, err)
	}
	if _, err := confinedChrootDest(root, "/../../etc/x"); err == nil {
		t.Error("a path that climbs out of the root must be refused")
	}
}

func TestPlaceDownloadReplacesAFinalSymlinkWithoutFollowingIt(t *testing.T) {
	installDownloadSeams(t, map[string][]byte{"sof.ri": []byte("firmware")})
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "host-file")
	if err := os.WriteFile(outside, []byte("host"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "usr", "lib", "fw"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("usr/lib", filepath.Join(root, "lib")); err != nil {
		t.Fatal(err)
	}
	// Ubuntu's own link, here pointing at an absolute host path.
	link := filepath.Join(root, "usr", "lib", "fw", "sof.ri")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	tmpl := downloadTemplate(config.AdditionalFileInfo{Final: "/lib/fw/sof.ri", Download: &config.AdditionalFileDownload{
		PackageDownload: config.PackageDownload{URL: "https://x.example.com/sof.ri", SHA256: strings.Repeat("a", 64)}}})

	if err := RunOverlayAdditionalFiles(tmpl, root, config.AdditionalFileStageDefault); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the link was not removed before the copy: %v", err)
	}
	if data, _ := os.ReadFile(outside); string(data) != "host" {
		t.Errorf("the link target was touched: %q", data)
	}
}

func TestPlaceDownloadLeavesTheLinkWhenTheDownloadFails(t *testing.T) {
	installDownloadSeams(t, map[string][]byte{})
	root := t.TempDir()
	link := filepath.Join(root, "f")
	if err := os.Symlink("elsewhere", link); err != nil {
		t.Fatal(err)
	}
	tmpl := downloadTemplate(config.AdditionalFileInfo{Final: "/f", Download: &config.AdditionalFileDownload{
		PackageDownload: config.PackageDownload{URL: "https://x.example.com/f", SHA256: strings.Repeat("a", 64)}}})
	if err := RunOverlayAdditionalFiles(tmpl, root, config.AdditionalFileStageDefault); err == nil {
		t.Fatal("the failing download must fail the stage")
	}
	if !isSymlink(link) {
		t.Error("nothing in the image may change before the download is verified")
	}
}

func TestPlaceDownloadRefusesToUnpackThroughASymlink(t *testing.T) {
	installDownloadSeams(t, map[string][]byte{"ucm.tar.gz": makeTarGz(t, ucmArchive)})
	root := t.TempDir()
	if err := os.Symlink("/etc", filepath.Join(root, "alsa")); err != nil {
		t.Fatal(err)
	}
	tmpl := downloadTemplate(config.AdditionalFileInfo{Final: "/alsa", Download: &config.AdditionalFileDownload{
		PackageDownload: config.PackageDownload{URL: "https://x.example.com/ucm.tar.gz", SHA256: strings.Repeat("a", 64)},
		Unpack:          &config.ArchiveUnpack{Path: "alsa-ucm-conf-1.2/ucm2", StripComponents: 1}}})
	err := RunOverlayAdditionalFiles(tmpl, root, config.AdditionalFileStageDefault)
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("err = %v, want a refusal to unpack through a link", err)
	}
}

func TestPlaceDownloadCopiesWithoutWritingThroughExistingFiles(t *testing.T) {
	origFile, origDir := copyAdditionalFileFn, copyAdditionalDirFn
	t.Cleanup(func() { copyAdditionalFileFn, copyAdditionalDirFn = origFile, origDir })
	var flags []string
	copyAdditionalFileFn = func(_, _, f string, _ bool) error { flags = append(flags, f); return nil }
	copyAdditionalDirFn = func(_, _, f string, _ bool) error { flags = append(flags, f); return nil }
	origDl := additionalDownloadFn
	t.Cleanup(func() { additionalDownloadFn = origDl })
	additionalDownloadFn = func(_ network.VerifiedDownload, dst string) error {
		if strings.HasSuffix(dst, ".tar.gz") {
			return os.WriteFile(dst, makeTarGz(t, ucmArchive), 0o600)
		}
		return os.WriteFile(dst, []byte("x"), 0o600)
	}
	sha := strings.Repeat("a", 64)
	tmpl := downloadTemplate(
		config.AdditionalFileInfo{Final: "/etc/f", Download: &config.AdditionalFileDownload{
			PackageDownload: config.PackageDownload{URL: "https://x.example.com/f", SHA256: sha}}},
		config.AdditionalFileInfo{Final: "/usr/share/d", Download: &config.AdditionalFileDownload{
			PackageDownload: config.PackageDownload{URL: "https://x.example.com/d.tar.gz", SHA256: sha},
			Unpack:          &config.ArchiveUnpack{}}},
	)
	if err := RunOverlayAdditionalFiles(tmpl, t.TempDir(), config.AdditionalFileStageDefault); err != nil {
		t.Fatal(err)
	}
	if len(flags) != 2 {
		t.Fatalf("copies = %v", flags)
	}
	for _, f := range flags {
		if !strings.Contains(f, "--remove-destination") {
			t.Errorf("flags %q: an existing file in the image (possibly a link) must be replaced, not written through", f)
		}
	}
}
