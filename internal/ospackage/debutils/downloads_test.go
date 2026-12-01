package debutils

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/network"
)

func fakeVerifiedDownload(t *testing.T, content map[string]string, seen *[]network.VerifiedDownload) {
	t.Helper()
	orig := verifiedDownloadFn
	t.Cleanup(func() { verifiedDownloadFn = orig })
	verifiedDownloadFn = func(d network.VerifiedDownload, dst string) error {
		*seen = append(*seen, d)
		return os.WriteFile(dst, []byte(content[filepath.Base(dst)]), 0o600)
	}
}

func TestPrepareLocalDownloadsAddsADebWithItsTokenAndHeaders(t *testing.T) {
	t.Setenv("ICT_TEST_TOKEN", "tok")
	var seen []network.VerifiedDownload
	fakeVerifiedDownload(t, map[string]string{"dev_1_amd64.deb": "deb"}, &seen)
	repo := t.TempDir()

	err := PrepareLocalDownloads(repo, []config.PackageDownload{{
		URL: "https://api.example.com/contents/dev_1_amd64.deb?ref=abc", SHA256: strings.Repeat("a", 64),
		TokenEnv: "ICT_TEST_TOKEN", Headers: map[string]string{"Accept": "application/vnd.github.raw"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0].Token != "tok" || seen[0].Headers["Accept"] == "" || seen[0].SHA256 != strings.Repeat("a", 64) {
		t.Fatalf("download spec = %+v", seen)
	}
	if _, err := os.Stat(filepath.Join(repo, "dev_1_amd64.deb")); err != nil {
		t.Errorf("the deb was not added to the repository: %v", err)
	}
}

func TestPrepareLocalDownloadsFailsWithoutTheTokenVariable(t *testing.T) {
	var seen []network.VerifiedDownload
	fakeVerifiedDownload(t, nil, &seen)
	os.Unsetenv("ICT_TEST_TOKEN_UNSET")
	err := PrepareLocalDownloads(t.TempDir(), []config.PackageDownload{{
		URL: "https://x.example.com/a.deb?secret=1", SHA256: strings.Repeat("a", 64), TokenEnv: "ICT_TEST_TOKEN_UNSET",
	}})
	if err == nil || !strings.Contains(err.Error(), "ICT_TEST_TOKEN_UNSET") || !strings.Contains(err.Error(), "sudo -E") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "secret=1") {
		t.Errorf("a query string must not be in the message: %v", err)
	}
	if len(seen) != 0 {
		t.Error("no request may be made without the token")
	}
}

func tarGzOf(t *testing.T, files map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestPrepareLocalDownloadsRejectsAnArchiveWithoutDebs(t *testing.T) {
	var seen []network.VerifiedDownload
	// A well-formed archive that holds no package.
	fakeVerifiedDownload(t, map[string]string{"x.tar.gz": tarGzOf(t, map[string]string{"README": "no packages here"})}, &seen)
	err := PrepareLocalDownloads(t.TempDir(), []config.PackageDownload{{URL: "https://x.example.com/x.tar.gz", SHA256: strings.Repeat("b", 64)}})
	if err == nil || !strings.Contains(err.Error(), "no .deb files") {
		t.Fatalf("err = %v, want the archive without packages to be refused", err)
	}
}

func TestPrepareLocalDownloadsRejectsAFileThatIsNotADeb(t *testing.T) {
	var seen []network.VerifiedDownload
	// Neither a .deb nor an archive: nothing is added, and the build must say so
	// instead of carrying on with a repository that lacks the package.
	fakeVerifiedDownload(t, map[string]string{"notes.txt": "hello"}, &seen)
	err := PrepareLocalDownloads(t.TempDir(), []config.PackageDownload{{URL: "https://x.example.com/notes.txt", SHA256: strings.Repeat("b", 64)}})
	if err == nil {
		t.Fatal("a download that adds no package must fail the build")
	}
}

func TestPrepareLocalDownloadsRejectsAnUnreadableArchive(t *testing.T) {
	var seen []network.VerifiedDownload
	fakeVerifiedDownload(t, map[string]string{"x.tar.gz": "not a tar"}, &seen)
	if err := PrepareLocalDownloads(t.TempDir(), []config.PackageDownload{{URL: "https://x.example.com/x.tar.gz", SHA256: strings.Repeat("b", 64)}}); err == nil {
		t.Fatal("want an error for an archive that cannot be read")
	}
}

func TestPrepareLocalDownloadsReadsTheCACert(t *testing.T) {
	var seen []network.VerifiedDownload
	fakeVerifiedDownload(t, map[string]string{"a.deb": "d"}, &seen)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, []byte("PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PrepareLocalDownloads(t.TempDir(), []config.PackageDownload{{URL: "https://x.example.com/a.deb", SHA256: strings.Repeat("c", 64), CACert: ca}}); err != nil {
		t.Fatal(err)
	}
	if string(seen[0].CACertPEM) != "PEM" {
		t.Errorf("CACertPEM = %q", seen[0].CACertPEM)
	}
	if err := PrepareLocalDownloads(t.TempDir(), []config.PackageDownload{{URL: "https://x.example.com/a.deb", SHA256: strings.Repeat("c", 64), CACert: "/nonexistent/ca.pem"}}); err == nil {
		t.Error("a missing caCert file must fail")
	}
}
