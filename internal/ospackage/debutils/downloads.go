package debutils

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/network"
)

// verifiedDownloadFn is the download seam, so the preparation is unit-testable
// without a network.
var verifiedDownloadFn = network.DownloadVerified

// PrepareLocalDownloads fetches the pinned developmental package files into the
// local repository at repoPath: a .deb is copied in, an archive has its .deb files
// extracted. Each file must match its sha256, or the build fails. A bearer token
// is read from the environment variable the download names; the build fails when
// that variable is unset rather than sending an unauthenticated request that a
// private server answers with a misleading 404.
func PrepareLocalDownloads(repoPath string, downloads []config.PackageDownload) error {
	if len(downloads) == 0 {
		return nil
	}
	if err := os.MkdirAll(repoPath, 0o755); err != nil {
		return fmt.Errorf("create repository path %s: %w", repoPath, err)
	}
	tmpDir, err := os.MkdirTemp("", "ict-downloads-*")
	if err != nil {
		return fmt.Errorf("create a temporary directory for downloads: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	for _, d := range downloads {
		name, err := network.FilenameFromURL(d.URL)
		if err != nil {
			return fmt.Errorf("download %q: %w", d.URL, err)
		}
		spec, err := network.NewVerifiedDownload(d.URL, d.SHA256, d.TokenEnv, d.Headers, d.CACert)
		if err != nil {
			return err
		}
		dst := filepath.Join(tmpDir, name)
		if err := verifiedDownloadFn(spec, dst); err != nil {
			return err
		}
		n, err := importOnlineFileToRepo(dst, repoPath)
		if err != nil {
			return fmt.Errorf("add %s to the local repository: %w", name, err)
		}
		if n == 0 {
			return fmt.Errorf("%s holds no .deb file", name)
		}
	}
	return nil
}
