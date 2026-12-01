package overlay

import (
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/file"
)

// isoDownloadFn is the download seam, so acquisition is unit-testable without a
// network.
var isoDownloadFn = downloadBaseline

// defaultISODownloadName is the workspace file name used when a baseline URL has
// no usable file name.
const defaultISODownloadName = "baseline.iso"

// acquireISO returns the path of the baseline ISO on the host. A local ISO is used
// where it is and never modified. A remote ISO is downloaded into dir; when the
// template pins a checksum, an ISO already in dir that matches it is reused, so a
// rebuild does not download several gigabytes again. A pinned checksum is always
// verified, and a download that fails it is removed.
func acquireISO(src *config.BaselineSource, dir string) (string, error) {
	if src.Path != "" {
		return acquireLocalISO(src)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create the ISO workspace %s: %w", dir, err)
	}
	name, err := isoDownloadName(src.URL)
	if err != nil {
		return "", err
	}
	dst := filepath.Join(dir, name)
	if src.SHA256 != "" {
		if sum, herr := file.SHA256(dst); herr == nil && sum == src.SHA256 {
			log.Infof("ISO overlay: reusing the verified baseline ISO %s", dst)
			return dst, nil
		}
	}
	if err := prepareDestination(dst); err != nil {
		return "", err
	}
	log.Infof("ISO overlay: downloading the baseline ISO from %s", redactURL(src.URL))
	if err := isoDownloadFn(src.URL, dst); err != nil {
		_ = os.Remove(dst)
		return "", fmt.Errorf("download the baseline ISO: %w", err)
	}
	if err := verifyISOChecksum(dst, src.SHA256); err != nil {
		_ = os.Remove(dst)
		return "", err
	}
	return dst, nil
}

func acquireLocalISO(src *config.BaselineSource) (string, error) {
	p := filepath.Clean(src.Path)
	fi, err := os.Stat(p)
	if err != nil {
		return "", fmt.Errorf("baseline ISO %s: %w", p, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("baseline ISO %s is not a regular file", p)
	}
	if err := verifyISOChecksum(p, src.SHA256); err != nil {
		return "", err
	}
	return p, nil
}

// verifyISOChecksum checks the file against want (lower-case hex), or does nothing
// when want is empty.
func verifyISOChecksum(isoFile, want string) error {
	if want == "" {
		return nil
	}
	got, err := file.SHA256(isoFile)
	if err != nil {
		return fmt.Errorf("checksum the baseline ISO: %w", err)
	}
	if got != want {
		return fmt.Errorf("baseline ISO %s has SHA-256 %s, but the template pins %s", isoFile, got, want)
	}
	return nil
}

// isoDownloadName picks a safe single-segment workspace file name from a URL.
func isoDownloadName(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("baseline.source.url is not a valid URL: %w", err)
	}
	name := path.Base(u.Path)
	if name == "." || name == "/" || strings.TrimSpace(name) == "" {
		return defaultISODownloadName, nil
	}
	if err := validatePathSegment(name); err != nil {
		return "", fmt.Errorf("baseline.source.url file name %q: %w", name, err)
	}
	return name, nil
}
