package config

import (
	"strings"
	"testing"

	"github.com/open-edge-platform/image-composer-tool/internal/config/validate"
)

const testISOSHA256 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func isoOverlayTemplate(imageType string) *ImageTemplate {
	return &ImageTemplate{
		Target: TargetInfo{OS: "ubuntu", Dist: "ubuntu26", Arch: "x86_64", ImageType: imageType},
		Baseline: &Baseline{
			Mode:   BaselineModeOverlay,
			Source: &BaselineSource{URL: "https://example.com/ubuntu.iso", Format: BaselineFormatISO, SHA256: testISOSHA256},
		},
	}
}

func TestValidateISOOverlay(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		mutate  func(*ImageTemplate)
		wantErr string
	}{
		{name: "iso baseline with iso output passes", mutate: func(*ImageTemplate) {}},
		{
			name: "iso baseline with a checksum passes",
			mutate: func(tmpl *ImageTemplate) {
				tmpl.Baseline.Source.SHA256 = strings.ToUpper(testISOSHA256)
			},
		},
		{
			name:    "iso baseline requires iso output",
			mutate:  func(tmpl *ImageTemplate) { tmpl.Target.ImageType = "raw" },
			wantErr: `requires target.imageType "iso"`,
		},
		{
			name: "iso output requires an iso baseline",
			mutate: func(tmpl *ImageTemplate) {
				tmpl.Baseline.Source = &BaselineSource{Path: "/tmp/u.raw", Format: BaselineFormatRaw}
			},
			wantErr: `requires baseline.source.format "iso"`,
		},
		{
			name:    "iso baseline is ubuntu only",
			mutate:  func(tmpl *ImageTemplate) { tmpl.Target.OS = "debian" },
			wantErr: `only supported for target.os "ubuntu"`,
		},
		{
			name:    "disk.maxSize is rejected",
			mutate:  func(tmpl *ImageTemplate) { tmpl.Disk.Size = "4GiB"; tmpl.Disk.MaxSize = "8GiB" },
			wantErr: "disk.maxSize is not supported",
		},
		{
			name: "replaceKernel.enableExtraModules is rejected",
			mutate: func(tmpl *ImageTemplate) {
				tmpl.OverlayPolicy = &OverlayPolicy{ReplaceKernel: &ReplaceKernel{Package: "linux-image-x", EnableExtraModules: "intel_vpu"}}
			},
			wantErr: "enableExtraModules is not supported",
		},
		{
			name:    "a url baseline without sha256 is rejected",
			mutate:  func(tmpl *ImageTemplate) { tmpl.Baseline.Source.SHA256 = "" },
			wantErr: "baseline.source.sha256 is required",
		},
		{
			name:    "a url baseline with a blank sha256 is rejected",
			mutate:  func(tmpl *ImageTemplate) { tmpl.Baseline.Source.SHA256 = "  " },
			wantErr: "baseline.source.sha256 is required",
		},
		{
			name: "a local path baseline without sha256 passes",
			mutate: func(tmpl *ImageTemplate) {
				tmpl.Baseline.Source = &BaselineSource{Path: "/tmp/ubuntu.iso", Format: BaselineFormatISO}
			},
		},
		{
			name:    "systemConfig.dkms enabled is rejected",
			mutate:  func(tmpl *ImageTemplate) { tmpl.SystemConfig.Dkms = Dkms{Enabled: true} },
			wantErr: "systemConfig.dkms is not supported",
		},
		{
			name:   "systemConfig.dkms present but disabled passes",
			mutate: func(tmpl *ImageTemplate) { tmpl.SystemConfig.Dkms = Dkms{Enabled: false} },
		},
		{
			name: "pool package mode passes",
			mutate: func(tmpl *ImageTemplate) {
				tmpl.OverlayPolicy = &OverlayPolicy{ISO: &OverlayISO{PackageMode: "pool", LayerName: "nvl-s"}}
			},
		},
		{
			name: "unknown package mode is rejected",
			mutate: func(tmpl *ImageTemplate) {
				tmpl.OverlayPolicy = &OverlayPolicy{ISO: &OverlayISO{PackageMode: "layer"}}
			},
			wantErr: "packageMode must be",
		},
		{
			name: "layer name with a dot is rejected",
			mutate: func(tmpl *ImageTemplate) {
				tmpl.OverlayPolicy = &OverlayPolicy{ISO: &OverlayISO{LayerName: "a.b"}}
			},
			wantErr: "layerName",
		},
		{
			name: "layer name with uppercase is rejected",
			mutate: func(tmpl *ImageTemplate) {
				tmpl.OverlayPolicy = &OverlayPolicy{ISO: &OverlayISO{LayerName: "NVL"}}
			},
			wantErr: "layerName",
		},
		{
			name: "a source id passes",
			mutate: func(tmpl *ImageTemplate) {
				tmpl.OverlayPolicy = &OverlayPolicy{ISO: &OverlayISO{Source: " ubuntu-desktop "}}
			},
		},
		{
			name: "a source id with a space inside is rejected",
			mutate: func(tmpl *ImageTemplate) {
				tmpl.OverlayPolicy = &OverlayPolicy{ISO: &OverlayISO{Source: "ubuntu desktop"}}
			},
			wantErr: "overlayPolicy.iso.source",
		},
		{
			name: "a source id with a slash is rejected",
			mutate: func(tmpl *ImageTemplate) {
				tmpl.OverlayPolicy = &OverlayPolicy{ISO: &OverlayISO{Source: "../x"}}
			},
			wantErr: "overlayPolicy.iso.source",
		},
		{
			name: "overlayPolicy.iso on a raw baseline is rejected",
			mutate: func(tmpl *ImageTemplate) {
				tmpl.Target.ImageType = "raw"
				tmpl.Baseline.Source = &BaselineSource{Path: "/tmp/u.raw"}
				tmpl.OverlayPolicy = &OverlayPolicy{ISO: &OverlayISO{}}
			},
			wantErr: "overlayPolicy.iso requires baseline.source.format",
		},
		{
			name: "checksum on a raw baseline is rejected",
			mutate: func(tmpl *ImageTemplate) {
				tmpl.Target.ImageType = "raw"
				tmpl.Baseline.Source = &BaselineSource{Path: "/tmp/u.raw", SHA256: testISOSHA256}
			},
			wantErr: "sha256 is only supported",
		},
		{
			name: "malformed checksum is rejected",
			mutate: func(tmpl *ImageTemplate) {
				tmpl.Baseline.Source.SHA256 = "abc"
			},
			wantErr: "64 hexadecimal",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tmpl := isoOverlayTemplate("iso")
			tt.mutate(tmpl)
			err := tmpl.validateBaseline()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestISOOverlayDefaults(t *testing.T) {
	t.Parallel()
	tmpl := isoOverlayTemplate("iso")
	tmpl.OverlayPolicy = &OverlayPolicy{ISO: &OverlayISO{}}
	tmpl.Baseline.Source.SHA256 = " " + strings.ToUpper(testISOSHA256) + " "
	if err := tmpl.validateBaseline(); err != nil {
		t.Fatal(err)
	}
	if got := tmpl.OverlayPolicy.ISO.PackageMode; got != OverlayISOPackageModePool {
		t.Errorf("PackageMode = %q, want %q", got, OverlayISOPackageModePool)
	}
	if got := tmpl.ISOLayerName(); got != OverlayISODefaultLayerName {
		t.Errorf("ISOLayerName() = %q, want %q", got, OverlayISODefaultLayerName)
	}
	if got := tmpl.Baseline.Source.SHA256; got != testISOSHA256 {
		t.Errorf("SHA256 = %q, want it trimmed and lower-cased", got)
	}

	noPolicy := isoOverlayTemplate("iso")
	if got := noPolicy.ISOLayerName(); got != OverlayISODefaultLayerName {
		t.Errorf("ISOLayerName() without a policy = %q, want %q", got, OverlayISODefaultLayerName)
	}
	if got := noPolicy.ISOSource(); got != "" {
		t.Errorf("ISOSource() without a policy = %q, want the ISO's default (empty)", got)
	}
	if got := tmpl.ISOSource(); got != "" {
		t.Errorf("ISOSource() with no source set = %q, want empty", got)
	}
}

func TestISOSourceIsTrimmedAndReturned(t *testing.T) {
	tmpl := isoOverlayTemplate("iso")
	tmpl.OverlayPolicy = &OverlayPolicy{ISO: &OverlayISO{Source: "  ubuntu-desktop  "}}
	if err := tmpl.validateBaseline(); err != nil {
		t.Fatal(err)
	}
	if got := tmpl.ISOSource(); got != "ubuntu-desktop" {
		t.Errorf("ISOSource() = %q, want it trimmed", got)
	}
}

func TestIsISOOverlay(t *testing.T) {
	t.Parallel()
	if !isoOverlayTemplate("iso").IsISOOverlay() {
		t.Error("an overlay of an iso baseline must report IsISOOverlay")
	}
	raw := isoOverlayTemplate("raw")
	raw.Baseline.Source.Format = BaselineFormatRaw
	if raw.IsISOOverlay() {
		t.Error("an overlay of a raw baseline must not report IsISOOverlay")
	}
	if (&ImageTemplate{}).IsISOOverlay() {
		t.Error("a template without a baseline must not report IsISOOverlay")
	}
	create := &ImageTemplate{Baseline: &Baseline{Mode: BaselineModeCreate}}
	if create.IsISOOverlay() {
		t.Error("a create-mode template must not report IsISOOverlay")
	}
}

func TestSchemaISOOverlay(t *testing.T) {
	t.Parallel()
	base := func(source, policy string) string {
		return `{
			"image": {"name": "ub", "version": "1.0.0"},
			"target": {"os": "ubuntu", "dist": "ubuntu26", "arch": "x86_64", "imageType": "iso"},
			"baseline": {"mode": "overlay", "source": ` + source + `}` + policy + `
		}`
	}
	good := `{"url": "https://example.com/u.iso", "format": "iso", "sha256": "` + testISOSHA256 + `"}`
	tests := []struct {
		name    string
		doc     string
		wantErr bool
	}{
		{name: "iso with checksum", doc: base(good, "")},
		{
			name: "iso policy block",
			doc:  base(good, `, "overlayPolicy": {"iso": {"packageMode": "pool", "layerName": "nvl-s"}}`),
		},
		{
			name:    "unknown package mode",
			doc:     base(good, `, "overlayPolicy": {"iso": {"packageMode": "layer"}}`),
			wantErr: true,
		},
		{
			name:    "layer name with a dot",
			doc:     base(good, `, "overlayPolicy": {"iso": {"layerName": "a.b"}}`),
			wantErr: true,
		},
		{
			name: "iso source id",
			doc:  base(good, `, "overlayPolicy": {"iso": {"source": "ubuntu-desktop"}}`),
		},
		{
			name:    "iso source id with a slash",
			doc:     base(good, `, "overlayPolicy": {"iso": {"source": "a/b"}}`),
			wantErr: true,
		},
		{
			name:    "unknown iso key",
			doc:     base(good, `, "overlayPolicy": {"iso": {"autoinstall": {}}}`),
			wantErr: true,
		},
		{
			name:    "short checksum",
			doc:     base(`{"url": "https://example.com/u.iso", "format": "iso", "sha256": "abc"}`, ""),
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validate.ValidateUserTemplateJSON([]byte(tt.doc))
			if tt.wantErr && err == nil {
				t.Fatal("expected a schema error, got none")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected schema error: %v", err)
			}
		})
	}
}

func TestPackageDownloadValidate(t *testing.T) {
	t.Parallel()
	good := PackageDownload{URL: "https://api.example.com/x/a.deb?ref=1", SHA256: testISOSHA256}
	tests := []struct {
		name    string
		mutate  func(*PackageDownload)
		wantErr string
	}{
		{name: "minimal", mutate: func(*PackageDownload) {}},
		{name: "an uppercase sha256 is accepted, as the schema and the downloader allow", mutate: func(d *PackageDownload) { d.SHA256 = strings.ToUpper(d.SHA256) }},
		{name: "token and headers", mutate: func(d *PackageDownload) {
			d.TokenEnv = "GALAXY_TOKEN"
			d.Headers = map[string]string{"Accept": "application/vnd.github.raw"}
			d.CACert = "/etc/ssl/ca.pem"
		}},
		{name: "http is refused", mutate: func(d *PackageDownload) { d.URL = "http://x.example.com/a.deb" }, wantErr: "https URL"},
		{name: "credentials in the url", mutate: func(d *PackageDownload) { d.URL = "https://u:p@x.example.com/a.deb" }, wantErr: "credentials"},
		{name: "no sha256", mutate: func(d *PackageDownload) { d.SHA256 = "" }, wantErr: "64-digit hex sha256"},
		{name: "short sha256", mutate: func(d *PackageDownload) { d.SHA256 = "abcd" }, wantErr: "64-digit hex sha256"},
		{name: "token env is not a name", mutate: func(d *PackageDownload) { d.TokenEnv = "A B" }, wantErr: "environment variable name"},
		{name: "authorization header", mutate: func(d *PackageDownload) { d.Headers = map[string]string{"authorization": "Bearer x"} }, wantErr: "tokenEnv"},
		{name: "header value with a newline", mutate: func(d *PackageDownload) { d.Headers = map[string]string{"Accept": "a\nX: b"} }, wantErr: "control character"},
		{name: "relative caCert", mutate: func(d *PackageDownload) { d.CACert = "ca.pem" }, wantErr: "absolute path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := good
			tt.mutate(&d)
			err := d.Validate("dev")
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestPackageRepositoryWithOnlyDownloadsIsValid(t *testing.T) {
	t.Parallel()
	repo := PackageRepository{Codename: "dev", PKey: "[trusted=yes]",
		Downloads: []PackageDownload{{URL: "https://x.example.com/a.deb", SHA256: testISOSHA256}}}
	if err := repo.ValidatePackageRepository(); err != nil {
		t.Fatal(err)
	}
	repo.Downloads[0].SHA256 = ""
	if err := repo.ValidatePackageRepository(); err == nil {
		t.Fatal("a download without a sha256 must be rejected")
	}
}

func TestValidateAdditionalFileDownloads(t *testing.T) {
	t.Parallel()
	dl := func() *AdditionalFileDownload {
		return &AdditionalFileDownload{PackageDownload: PackageDownload{URL: "https://x.example.com/a.tar.gz", SHA256: testISOSHA256}}
	}
	tests := []struct {
		name    string
		mutate  func(*ImageTemplate)
		wantErr string
	}{
		{name: "file download", mutate: func(*ImageTemplate) {}},
		{name: "unpack with strip and path", mutate: func(tm *ImageTemplate) {
			tm.SystemConfig.AdditionalFiles[0].Download.Unpack = &ArchiveUnpack{Path: "pkg/ucm2", StripComponents: 1}
		}},
		{name: "create mode is refused", mutate: func(tm *ImageTemplate) { tm.Baseline = nil }, wantErr: "only supported in overlay mode"},
		{name: "local and download", mutate: func(tm *ImageTemplate) { tm.SystemConfig.AdditionalFiles[0].Local = "/tmp/x" }, wantErr: "not both"},
		{name: "relative final", mutate: func(tm *ImageTemplate) { tm.SystemConfig.AdditionalFiles[0].Final = "etc/x" }, wantErr: "absolute path"},
		{name: "http url", mutate: func(tm *ImageTemplate) { tm.SystemConfig.AdditionalFiles[0].Download.URL = "http://x.example.com/a" }, wantErr: "https URL"},
		{name: "unpack of a non-archive", mutate: func(tm *ImageTemplate) {
			tm.SystemConfig.AdditionalFiles[0].Download.URL = "https://x.example.com/a.zip"
			tm.SystemConfig.AdditionalFiles[0].Download.Unpack = &ArchiveUnpack{}
		}, wantErr: "unpack supports"},
		{name: "unpack path escapes", mutate: func(tm *ImageTemplate) {
			tm.SystemConfig.AdditionalFiles[0].Download.Unpack = &ArchiveUnpack{Path: "../x"}
		}, wantErr: "clean relative path"},
		{name: "strip too large", mutate: func(tm *ImageTemplate) {
			tm.SystemConfig.AdditionalFiles[0].Download.Unpack = &ArchiveUnpack{StripComponents: 99}
		}, wantErr: "stripComponents"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tm := isoOverlayTemplate("iso")
			tm.SystemConfig.AdditionalFiles = []AdditionalFileInfo{{Final: "/usr/share/alsa", Download: dl()}}
			tt.mutate(tm)
			err := tm.validateAdditionalFileDownloads()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestGetAdditionalFileInfoLeavesDownloadsToTheOverlay(t *testing.T) {
	t.Parallel()
	tm := isoOverlayTemplate("iso")
	tm.SystemConfig.AdditionalFiles = []AdditionalFileInfo{
		{Final: "/etc/x", Download: &AdditionalFileDownload{PackageDownload: PackageDownload{URL: "https://x.example.com/x", SHA256: testISOSHA256}}},
	}
	if got := tm.GetAdditionalFileInfo(); len(got) != 0 {
		t.Errorf("create-mode file list = %v, want it to leave downloads out", got)
	}
	if got := tm.GetAdditionalFileDownloads(); len(got) != 1 {
		t.Errorf("downloads = %v", got)
	}
}
