package overlay

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-edge-platform/image-composer-tool/internal/utils/shell"
)

const testPoolRelease = `Origin: Ubuntu
Label: Ubuntu
Suite: resolute
Codename: resolute
Architectures: amd64
Components: main restricted
SHA256:
 0000000000000000000000000000000000000000000000000000000000000000           125415 main/binary-amd64/Packages
 1111111111111111111111111111111111111111111111111111111111111111            31972 main/binary-amd64/Packages.gz
 2222222222222222222222222222222222222222222222222222222222222222           100074 restricted/binary-amd64/Packages
`

const testPoolIndex = `Package: bzip2
Version: 1.0.8-6build2
Architecture: amd64
Filename: pool/main/b/bzip2/bzip2_1.0.8-6build2_amd64.deb
Size: 40000
SHA256: aaaa

`

func hexSHA256(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

func TestPackagesStanza(t *testing.T) {
	t.Parallel()
	control := "Package: hello\nVersion: 2.10-5\nSize: 1\nSHA256: stale\nDescription: greets\n a long\n description\nFilename: old\n"
	got := packagesStanza(control, "pool/main/h/hello/hello.deb", 26068, "md5v", "shav")
	want := "Package: hello\nVersion: 2.10-5\nDescription: greets\n a long\n description\n" +
		"Filename: pool/main/h/hello/hello.deb\nSize: 26068\nMD5sum: md5v\nSHA256: shav\n\n"
	if got != want {
		t.Fatalf("stanza =\n%q\nwant\n%q", got, want)
	}
}

func TestPoolPath(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"hello":         "pool/main/h/hello/x.deb",
		"libva2":        "pool/main/libv/libva2/x.deb",
		"lib":           "pool/main/l/lib/x.deb",
		"linux-image-7": "pool/main/l/linux-image-7/x.deb",
	} {
		if got := poolPath(name, "x.deb"); got != want {
			t.Errorf("poolPath(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestPackagesInIndex(t *testing.T) {
	t.Parallel()
	have := packagesInIndex([]byte(testPoolIndex + "Package: other\nVersion: 1\nArchitecture: all\n\n"))
	if !have[packageKey("bzip2", "1.0.8-6build2", "amd64")] || !have[packageKey("other", "1", "all")] {
		t.Fatalf("index not parsed: %v", have)
	}
	if have[packageKey("bzip2", "2", "amd64")] {
		t.Fatal("a different version must not match")
	}
}

func TestUpdateReleaseHashes(t *testing.T) {
	t.Parallel()
	packages, gz := []byte("new packages"), []byte("new gz")
	got, err := updateReleaseHashes(testPoolRelease, map[string][]byte{
		poolIndexRelPath:         packages,
		poolIndexRelPath + ".gz": gz,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, " "+hexSHA256(packages)+"               12 main/binary-amd64/Packages\n") {
		t.Errorf("Packages entry not refreshed:\n%s", got)
	}
	if !strings.Contains(got, " "+hexSHA256(gz)+"                6 main/binary-amd64/Packages.gz\n") {
		t.Errorf("Packages.gz entry not refreshed:\n%s", got)
	}
	if !strings.Contains(got, "2222222222222222222222222222222222222222222222222222222222222222           100074 restricted/binary-amd64/Packages") {
		t.Error("an index the overlay does not touch must be left alone")
	}
	if !strings.HasPrefix(got, "Origin: Ubuntu\n") || !strings.HasSuffix(got, "\n") {
		t.Error("the Release header and trailing newline must be preserved")
	}
}

func TestUpdateReleaseHashesRefreshesEveryChecksumBlock(t *testing.T) {
	t.Parallel()
	release := "Origin: Ubuntu\nMD5Sum:\n " + strings.Repeat("0", 32) + " 5 main/binary-amd64/Packages\n" +
		"SHA512:\n " + strings.Repeat("0", 128) + " 5 main/binary-amd64/Packages\n"
	got, err := updateReleaseHashes(release, map[string][]byte{poolIndexRelPath: []byte("abc")})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, strings.Repeat("0", 32)) {
		t.Fatalf("a stale checksum block survived:\n%s", got)
	}
	if !strings.Contains(got, "900150983cd24fb0d6963f7d28e17f72") { // md5("abc")
		t.Errorf("MD5Sum block not refreshed:\n%s", got)
	}
}

func TestUpdateReleaseHashesRejectsAnUnlistedIndex(t *testing.T) {
	t.Parallel()
	_, err := updateReleaseHashes("Origin: x\nSHA256:\n "+strings.Repeat("0", 64)+" 5 other\n",
		map[string][]byte{poolIndexRelPath: []byte("x")})
	if err == nil || !strings.Contains(err.Error(), poolIndexRelPath) {
		t.Fatalf("err = %v, want the unlisted index named", err)
	}
}

// poolFixture builds a fake mounted ISO with a one-package pool.
func poolFixture(t *testing.T) (*isoPool, string) {
	t.Helper()
	iso, stage := t.TempDir(), t.TempDir()
	suite := filepath.Join(iso, "dists", "resolute")
	if err := os.MkdirAll(filepath.Join(suite, "main", "binary-amd64"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(suite, "Release"), []byte(testPoolRelease), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(suite, poolIndexRelPath), []byte(testPoolIndex), 0o644); err != nil {
		t.Fatal(err)
	}
	return &isoPool{isoRoot: iso, stage: stage, suite: "resolute"}, t.TempDir()
}

func fakeDebControl(t *testing.T) {
	t.Helper()
	orig := debControlFn
	t.Cleanup(func() { debControlFn = orig })
	debControlFn = func(path string) (string, error) {
		name := strings.SplitN(filepath.Base(path), "_", 2)[0]
		return "Package: " + name + "\nVersion: 1.0\nArchitecture: amd64\nDescription: test\n", nil
	}
}

func TestIsoPoolAdd(t *testing.T) {
	fakeDebControl(t)
	pool, debDir := poolFixture(t)
	hello := filepath.Join(debDir, "hello_1.0_amd64.deb")
	bzip := filepath.Join(debDir, "bzip2_1.0.8-6build2_amd64.deb")
	for _, p := range []string{hello, bzip} {
		if err := os.WriteFile(p, []byte("deb "+filepath.Base(p)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	debs := []poolDeb{
		{pkg: ResolvedPackage{Name: "hello", Version: "1.0", Arch: "amd64"}, path: hello},
		{pkg: ResolvedPackage{Name: "bzip2", Version: "1.0.8-6build2", Arch: "amd64"}, path: bzip},
	}

	written, skipped, err := pool.add(debs)
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped) != 1 || skipped[0] != "bzip2=1.0.8-6build2" {
		t.Fatalf("skipped = %v, want the package the pool already has", skipped)
	}
	wantFiles := []string{
		"pool/main/h/hello/hello_1.0_amd64.deb",
		"dists/resolute/Release",
		"dists/resolute/main/binary-amd64/Packages",
		"dists/resolute/main/binary-amd64/Packages.gz",
	}
	for _, rel := range wantFiles {
		if _, err := os.Stat(filepath.Join(pool.stage, rel)); err != nil {
			t.Errorf("%s was not staged: %v", rel, err)
		}
	}
	if len(written) != len(wantFiles) {
		t.Errorf("written = %v", written)
	}

	index, err := os.ReadFile(filepath.Join(pool.stage, "dists/resolute/main/binary-amd64/Packages"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(index), "Package: bzip2") || !strings.Contains(string(index), "Package: hello") {
		t.Fatalf("index must keep the old stanza and add the new one:\n%s", index)
	}
	if !strings.Contains(string(index), "Filename: pool/main/h/hello/hello_1.0_amd64.deb") {
		t.Errorf("new stanza has no Filename:\n%s", index)
	}

	gzData, err := os.ReadFile(filepath.Join(pool.stage, "dists/resolute/main/binary-amd64/Packages.gz"))
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gzData))
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := io.ReadAll(zr)
	if !bytes.Equal(plain, index) {
		t.Error("Packages.gz must decompress to Packages")
	}

	release, _ := os.ReadFile(filepath.Join(pool.stage, "dists/resolute/Release"))
	if !strings.Contains(string(release), hexSHA256(index)) || !strings.Contains(string(release), hexSHA256(gzData)) {
		t.Errorf("Release does not carry the checksums of the new indexes:\n%s", release)
	}
}

func TestIsoPoolAddWithNothingNewWritesNothing(t *testing.T) {
	fakeDebControl(t)
	pool, debDir := poolFixture(t)
	bzip := filepath.Join(debDir, "bzip2_1.0.8-6build2_amd64.deb")
	if err := os.WriteFile(bzip, []byte("deb"), 0o644); err != nil {
		t.Fatal(err)
	}
	written, skipped, err := pool.add([]poolDeb{{pkg: ResolvedPackage{Name: "bzip2", Version: "1.0.8-6build2", Arch: "amd64"}, path: bzip}})
	if err != nil || len(written) != 0 || len(skipped) != 1 {
		t.Fatalf("written = %v, skipped = %v, err = %v", written, skipped, err)
	}
	if entries, _ := os.ReadDir(pool.stage); len(entries) != 0 {
		t.Fatalf("the staging tree must stay empty, has %d entries", len(entries))
	}
}

func TestIsoPoolAddFailsWithoutAnIndex(t *testing.T) {
	pool := &isoPool{isoRoot: t.TempDir(), stage: t.TempDir(), suite: "resolute"}
	if _, _, err := pool.add(nil); err == nil || !strings.Contains(err.Error(), "pool index") {
		t.Fatalf("err = %v", err)
	}
}

func TestPoolSignerSignsAndExportsAKey(t *testing.T) {
	if ok, err := shell.IsCommandExist("gpg", shell.HostPath); err != nil || !ok {
		t.Skip("gpg is not installed")
	}
	s, err := newPoolSigner()
	if err != nil {
		t.Fatal(err)
	}
	home := s.home
	defer func() {
		s.close()
		if _, statErr := os.Stat(home); !os.IsNotExist(statErr) {
			t.Error("close must delete the key directory")
		}
	}()

	dir := t.TempDir()
	release := filepath.Join(dir, "Release")
	if err := os.WriteFile(release, []byte("Origin: test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sig := filepath.Join(dir, "Release.gpg")
	if err := s.signDetached(release, sig); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(sig)
	if !strings.HasPrefix(string(data), "-----BEGIN PGP SIGNATURE-----") {
		t.Fatalf("the signature must be ASCII-armored for apt, got %q", data[:min(len(data), 40)])
	}
	if _, err := shell.ExecCmd("gpg --homedir "+shell.QuoteArg(home)+" --verify "+shell.QuoteArg(sig)+" "+shell.QuoteArg(release),
		false, shell.HostPath, nil); err != nil {
		t.Fatalf("the signature does not verify: %v", err)
	}
	key, err := s.publicKey()
	if err != nil || !strings.Contains(key, "BEGIN PGP PUBLIC KEY BLOCK") {
		t.Fatalf("publicKey = %q, %v", key, err)
	}
}

// gzipOnlyPoolFixture is an Ubuntu 24.04 style pool: the Packages index exists only
// as Packages.gz, though the Release file lists both.
func gzipOnlyPoolFixture(t *testing.T, release string) (*isoPool, string) {
	t.Helper()
	pool, debDir := poolFixture(t)
	dir := filepath.Join(pool.isoRoot, "dists", "resolute", "main", "binary-amd64")
	if err := os.Remove(filepath.Join(dir, "Packages")); err != nil {
		t.Fatal(err)
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(testPoolIndex))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Packages.gz"), gz.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if release != "" {
		if err := os.WriteFile(filepath.Join(pool.isoRoot, "dists", "resolute", "Release"), []byte(release), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return pool, debDir
}

func addHello(t *testing.T, pool *isoPool, debDir string) {
	t.Helper()
	hello := filepath.Join(debDir, "hello_1.0_amd64.deb")
	if err := os.WriteFile(hello, []byte("deb hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pool.add([]poolDeb{{pkg: ResolvedPackage{Name: "hello", Version: "1.0", Arch: "amd64"}, path: hello}}); err != nil {
		t.Fatal(err)
	}
}

func TestIsoPoolAddKeepsAGzipOnlyIndexGzipOnly(t *testing.T) {
	fakeDebControl(t)
	pool, debDir := gzipOnlyPoolFixture(t, "")
	addHello(t, pool, debDir)

	idx := filepath.Join(pool.stage, "dists/resolute/main/binary-amd64")
	if _, err := os.Stat(filepath.Join(idx, "Packages")); !os.IsNotExist(err) {
		t.Errorf("the plain Packages must not be created on media that do not carry it: %v", err)
	}
	gzData, err := os.ReadFile(filepath.Join(idx, "Packages.gz"))
	if err != nil {
		t.Fatalf("Packages.gz was not staged: %v", err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gzData))
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := io.ReadAll(zr)
	if !strings.Contains(string(plain), "Package: bzip2") || !strings.Contains(string(plain), "Package: hello") {
		t.Fatalf("the index must keep the old stanza and add the new one:\n%s", plain)
	}
	// Release lists the plain file too; its entry must not be left stale.
	release, _ := os.ReadFile(filepath.Join(pool.stage, "dists/resolute/Release"))
	if !strings.Contains(string(release), hexSHA256(plain)) || !strings.Contains(string(release), hexSHA256(gzData)) {
		t.Errorf("Release does not carry the checksums of the new index:\n%s", release)
	}
	if strings.Contains(string(release), strings.Repeat("0", 64)) {
		t.Errorf("the plain Packages entry in Release is stale:\n%s", release)
	}
}

func TestIsoPoolAddWhenReleaseListsOnlyTheGzip(t *testing.T) {
	fakeDebControl(t)
	release := "Origin: Ubuntu\nSuite: resolute\nSHA256:\n " + strings.Repeat("1", 64) + " 31972 main/binary-amd64/Packages.gz\n"
	pool, debDir := gzipOnlyPoolFixture(t, release)
	addHello(t, pool, debDir)
	got, _ := os.ReadFile(filepath.Join(pool.stage, "dists/resolute/Release"))
	if strings.Contains(string(got), "main/binary-amd64/Packages\n") {
		t.Errorf("an entry the Release did not have must not be added:\n%s", got)
	}
	if strings.Contains(string(got), strings.Repeat("1", 64)) {
		t.Errorf("the Packages.gz entry is stale:\n%s", got)
	}
}

func TestReadPoolIndexRejectsABrokenGzip(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Packages.gz"), []byte("not gzip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readPoolIndex(filepath.Join(dir, "Packages")); err == nil {
		t.Fatal("a broken Packages.gz must be an error")
	}
	if _, _, err := readPoolIndex(filepath.Join(dir, "nothing", "Packages")); err == nil {
		t.Fatal("a missing index must be an error")
	}
}
