package overlay

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
)

func sumHex(data string) string {
	s := sha256.Sum256([]byte(data))
	return hex.EncodeToString(s[:])
}

func writeTempFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAcquireISOLocal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	iso := writeTempFile(t, dir, "u.iso", "iso bytes")

	got, err := acquireISO(&config.BaselineSource{Path: iso, SHA256: sumHex("iso bytes")}, dir)
	if err != nil || got != iso {
		t.Fatalf("acquireISO = %q, %v; want the file used in place", got, err)
	}
	if _, err := acquireISO(&config.BaselineSource{Path: iso}, dir); err != nil {
		t.Fatalf("an unpinned local ISO must be accepted: %v", err)
	}
}

func TestAcquireISOLocalRejects(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	iso := writeTempFile(t, dir, "u.iso", "iso bytes")
	tests := []struct {
		name string
		src  *config.BaselineSource
		want string
	}{
		{"checksum mismatch", &config.BaselineSource{Path: iso, SHA256: sumHex("other")}, "pins"},
		{"missing file", &config.BaselineSource{Path: filepath.Join(dir, "none.iso")}, "none.iso"},
		{"directory", &config.BaselineSource{Path: dir}, "not a regular file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := acquireISO(tt.src, dir)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want one containing %q", err, tt.want)
			}
			// Checked here, after the call: a parallel subtest only runs once the parent
			// function has returned, so a check in the parent would see nothing.
			if _, err := os.Stat(iso); err != nil {
				t.Fatal("a rejected local ISO must never be removed")
			}
		})
	}
}

func fakeISODownload(t *testing.T, content string, calls *int) {
	t.Helper()
	orig := isoDownloadFn
	t.Cleanup(func() { isoDownloadFn = orig })
	isoDownloadFn = func(_, dst string) error {
		*calls++
		return os.WriteFile(dst, []byte(content), 0o600)
	}
}

func TestAcquireISODownloadsAndVerifies(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	fakeISODownload(t, "downloaded", &calls)

	src := &config.BaselineSource{URL: "https://example.com/pub/ubuntu-26.04.iso?x=1", SHA256: sumHex("downloaded")}
	got, err := acquireISO(src, dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != filepath.Join(dir, "ubuntu-26.04.iso") || calls != 1 {
		t.Fatalf("got %q after %d downloads", got, calls)
	}

	// The same pinned ISO is reused rather than downloaded again.
	if _, err := acquireISO(src, dir); err != nil || calls != 1 {
		t.Fatalf("reuse: err = %v, downloads = %d, want the cached file reused", err, calls)
	}
}

func TestAcquireISOOverwritesAStaleDownload(t *testing.T) {
	dir := t.TempDir()
	writeTempFile(t, dir, "u.iso", "stale")
	calls := 0
	fakeISODownload(t, "fresh", &calls)

	got, err := acquireISO(&config.BaselineSource{URL: "https://example.com/u.iso", SHA256: sumHex("fresh")}, dir)
	if err != nil || calls != 1 {
		t.Fatalf("err = %v, downloads = %d", err, calls)
	}
	if data, _ := os.ReadFile(got); string(data) != "fresh" {
		t.Fatalf("content = %q, want the fresh download", data)
	}
}

func TestAcquireISORemovesADownloadThatFailsItsChecksum(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	fakeISODownload(t, "tampered", &calls)

	_, err := acquireISO(&config.BaselineSource{URL: "https://example.com/u.iso", SHA256: sumHex("expected")}, dir)
	if err == nil || !strings.Contains(err.Error(), "pins") {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "u.iso")); !os.IsNotExist(statErr) {
		t.Fatal("an ISO that fails its checksum must not be left in the workspace")
	}
}

func TestAcquireISODownloadFailure(t *testing.T) {
	dir := t.TempDir()
	orig := isoDownloadFn
	t.Cleanup(func() { isoDownloadFn = orig })
	isoDownloadFn = func(string, string) error { return errors.New("connection reset") }

	_, err := acquireISO(&config.BaselineSource{URL: "https://example.com/u.iso"}, dir)
	if err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("err = %v", err)
	}
}

func TestISODownloadName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		url     string
		want    string
		wantErr bool
	}{
		{url: "https://example.com/a/ubuntu.iso?x=1#frag", want: "ubuntu.iso"},
		{url: "https://example.com/", want: defaultISODownloadName},
		{url: "https://example.com", want: defaultISODownloadName},
		{url: "https://example.com/a/..", wantErr: true},
		{url: "https://example.com/a/%2e%2e", wantErr: true},
	}
	for _, tt := range tests {
		got, err := isoDownloadName(tt.url)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("isoDownloadName(%q) = %q, %v; want %q (err %v)", tt.url, got, err, tt.want, tt.wantErr)
		}
	}
}
