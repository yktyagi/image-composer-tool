package config

import (
	"fmt"
	"path"
	"strings"
)

// AdditionalFileDownload fetches an additionalFiles entry at build time instead of
// reading it from the host: the file is downloaded over https, checked against its
// pinned sha256 and placed at the entry's final path. Overlay builds only.
type AdditionalFileDownload struct {
	PackageDownload `yaml:",inline"`
	// Unpack extracts a .tar, .tar.gz or .tgz download into the directory named by
	// final, instead of placing the archive file there.
	Unpack *ArchiveUnpack `yaml:"unpack,omitempty"`
}

// ArchiveUnpack selects what to extract from an archive.
type ArchiveUnpack struct {
	// Path is the member to extract, as it is named in the archive: a file, or a
	// directory with everything below it. Empty extracts the whole archive.
	Path string `yaml:"path,omitempty"`
	// StripComponents drops this many leading path elements from every extracted
	// name, as tar's --strip-components does. The match against Path is made before
	// the elements are dropped.
	StripComponents int `yaml:"stripComponents,omitempty"`
}

const maxStripComponents = 16

// Validate checks the download of the additionalFiles entry that ends up at final.
func (d AdditionalFileDownload) Validate(final string) error {
	label := "additionalFiles " + final
	if err := d.PackageDownload.Validate(label); err != nil {
		return err
	}
	if d.Unpack == nil {
		return nil
	}
	name := strings.ToLower(path.Base(strings.SplitN(d.URL, "?", 2)[0]))
	if !strings.HasSuffix(name, ".tar") && !strings.HasSuffix(name, ".tar.gz") && !strings.HasSuffix(name, ".tgz") {
		return fmt.Errorf("%s: unpack supports .tar, .tar.gz and .tgz downloads, not %q", label, name)
	}
	if d.Unpack.StripComponents < 0 || d.Unpack.StripComponents > maxStripComponents {
		return fmt.Errorf("%s: unpack.stripComponents must be between 0 and %d", label, maxStripComponents)
	}
	if p := d.Unpack.Path; p != "" {
		if strings.HasPrefix(p, "/") || path.Clean(p) != strings.TrimSuffix(p, "/") || strings.HasPrefix(path.Clean(p), "..") {
			return fmt.Errorf("%s: unpack.path %q must be a clean relative path inside the archive", label, p)
		}
	}
	return nil
}

// GetAdditionalFileDownloads returns the additionalFiles entries that are
// downloaded at build time. GetAdditionalFileInfo does not return them: they have
// no host file for the create-mode copy step to read.
func (t *ImageTemplate) GetAdditionalFileDownloads() []AdditionalFileInfo {
	var out []AdditionalFileInfo
	for _, f := range t.SystemConfig.AdditionalFiles {
		if f.Download != nil {
			out = append(out, f)
		}
	}
	return out
}

// validateAdditionalFileDownloads checks the entries that download their file.
func (t *ImageTemplate) validateAdditionalFileDownloads() error {
	for _, f := range t.SystemConfig.AdditionalFiles {
		if f.Download == nil {
			continue
		}
		if !t.IsOverlayMode() {
			return fmt.Errorf("additionalFiles %s: 'download' is only supported in overlay mode (baseline.mode: overlay)", f.Final)
		}
		if strings.TrimSpace(f.Local) != "" {
			return fmt.Errorf("additionalFiles %s: set either 'local' or 'download', not both", f.Final)
		}
		if !strings.HasPrefix(f.Final, "/") {
			return fmt.Errorf("additionalFiles: final %q of a download must be an absolute path in the image", f.Final)
		}
		if err := f.Download.Validate(f.Final); err != nil {
			return err
		}
	}
	return nil
}
