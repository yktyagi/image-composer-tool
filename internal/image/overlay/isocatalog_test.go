package overlay

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func loadInstallSources(t *testing.T, name string) *installSources {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "iso", name))
	if err != nil {
		t.Fatal(err)
	}
	c, err := parseInstallSources(data)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func layersOn(files ...string) func(string) bool {
	set := map[string]bool{}
	for _, f := range files {
		set[f] = true
	}
	return func(f string) bool { return set[f] }
}

func TestDefaultSourceDesktop(t *testing.T) {
	t.Parallel()
	src, err := loadInstallSources(t, "desktop-install-sources.yaml").defaultSource()
	if err != nil {
		t.Fatal(err)
	}
	if src.ID != "ubuntu-desktop-minimal" || src.Path != "minimal.squashfs" || src.Variation != "minimal" {
		t.Fatalf("default source = %+v, want ubuntu-desktop-minimal / minimal.squashfs / minimal", src)
	}
	if len(src.Langs) == 0 || src.Langs[0] != "de" {
		t.Fatalf("Langs = %v, want the preinstalled languages", src.Langs)
	}
	if src.Variant != "desktop" {
		t.Fatalf("Variant = %q, want desktop", src.Variant)
	}
}

func TestDefaultSourceServerHasNoVariationOrLanguages(t *testing.T) {
	t.Parallel()
	src, err := loadInstallSources(t, "server-install-sources.yaml").defaultSource()
	if err != nil {
		t.Fatal(err)
	}
	if src.ID != "ubuntu-server" || src.Path != "ubuntu-server-minimal.ubuntu-server.squashfs" {
		t.Fatalf("default source = %+v", src)
	}
	if src.Variation != "" || len(src.Langs) != 0 {
		t.Fatalf("server source must have no variation or languages, got %+v", src)
	}
	if src.Variant != isoServerVariant {
		t.Fatalf("Variant = %q, want %q", src.Variant, isoServerVariant)
	}
}

func TestDefaultSourceFallsBackToFirst(t *testing.T) {
	t.Parallel()
	c, err := parseInstallSources([]byte("sources:\n- id: a\n  type: fsimage-layered\n  path: a.squashfs\n- id: b\n  type: fsimage-layered\n  path: b.squashfs\n"))
	if err != nil {
		t.Fatal(err)
	}
	src, err := c.defaultSource()
	if err != nil || src.ID != "a" {
		t.Fatalf("defaultSource() = %+v, %v; want the first source", src, err)
	}
}

func TestParseInstallSourcesRejectsBadInput(t *testing.T) {
	t.Parallel()
	for name, doc := range map[string]string{
		"not yaml":     "sources: [",
		"a scalar":     "just text\n",
		"no sources":   "version: 2\n",
		"empty source": "sources: []\n",
		"empty list":   "[]\n",
	} {
		if _, err := parseInstallSources([]byte(doc)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	c, err := parseInstallSources([]byte("sources:\n- id: a\n  type: fsimage-layered\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.defaultSource(); err == nil || !strings.Contains(err.Error(), "no layer path") {
		t.Fatalf("a source without a path must be rejected, got %v", err)
	}
}

func TestDefaultSourceMustBeLayered(t *testing.T) {
	t.Parallel()
	for name, doc := range map[string]string{
		"a plain image":  "sources:\n- id: server-minimal\n  type: fsimage\n  path: server-minimal.squashfs\n",
		"no type at all": "sources:\n- id: a\n  path: a.squashfs\n",
	} {
		c, err := parseInstallSources([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.defaultSource(); err == nil || !strings.Contains(err.Error(), "fsimage-layered") {
			t.Errorf("%s: err = %v; the overlay layer would become the whole root filesystem", name, err)
		}
	}
	// Only the default matters: a plain image that is not the default is left alone.
	c, err := parseInstallSources([]byte("sources:\n- id: plain\n  type: fsimage\n  path: p.squashfs\n- default: true\n  id: layered\n  type: fsimage-layered\n  path: l.squashfs\n"))
	if err != nil {
		t.Fatal(err)
	}
	if src, err := c.defaultSource(); err != nil || src.ID != "layered" {
		t.Fatalf("defaultSource() = %+v, %v", src, err)
	}
}

func TestStackBase(t *testing.T) {
	t.Parallel()
	desktop, err := loadInstallSources(t, "desktop-install-sources.yaml").defaultSource()
	if err != nil {
		t.Fatal(err)
	}
	server, err := loadInstallSources(t, "server-install-sources.yaml").defaultSource()
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		src     *isoSource
		have    func(string) bool
		want    string
		wantErr bool
	}{
		{"prefers english", desktop, layersOn("minimal.en.squashfs", "minimal.de.squashfs"), "minimal.en", false},
		{"falls back to no-languages", desktop, layersOn("minimal.no-languages.squashfs"), "minimal.no-languages", false},
		{"falls back to another language", desktop, layersOn("minimal.de.squashfs"), "minimal.de", false},
		{"no language layer on the iso", desktop, layersOn("minimal.squashfs"), "", true},
		{"server has no language layers", server, layersOn(), "ubuntu-server-minimal.ubuntu-server", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := tt.src.stackBase(tt.have)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("stackBase = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLayerStackAndOverlayFile(t *testing.T) {
	t.Parallel()
	got := layerStack("minimal.standard.en")
	want := []string{"minimal.squashfs", "minimal.standard.squashfs", "minimal.standard.en.squashfs"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("layerStack = %v, want %v", got, want)
	}
	if got := overlayLayerFile("minimal.standard.en", "nvl"); got != "minimal.standard.en.nvl.squashfs" {
		t.Fatalf("overlayLayerFile = %q", got)
	}
	if got := layerStack("only"); len(got) != 1 || got[0] != "only.squashfs" {
		t.Fatalf("layerStack of a single level = %v", got)
	}
}

func TestAddOverlaySourceDesktop(t *testing.T) {
	t.Parallel()
	c := loadInstallSources(t, "desktop-install-sources.yaml")
	src, err := c.defaultSource()
	if err != nil {
		t.Fatal(err)
	}
	out, err := c.addOverlaySource(src, "minimal.en.nvl.squashfs", "nvl", "linux-image-7.3-intel")
	if err != nil {
		t.Fatal(err)
	}

	var doc struct {
		Kernel  struct{ Default string }
		Sources []map[string]any
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Kernel.Default != "linux-image-7.3-intel" {
		t.Errorf("kernel.default = %q", doc.Kernel.Default)
	}
	defaults := 0
	for _, s := range doc.Sources {
		if s["default"] == true {
			defaults++
		}
	}
	if defaults != 1 {
		t.Fatalf("%d default sources, want exactly the new one", defaults)
	}
	if len(doc.Sources) != 1 {
		t.Fatalf("the output catalog must offer only the overlay's source, got %d: %v", len(doc.Sources), doc.Sources)
	}
	added := doc.Sources[0]
	if added["id"] != "ubuntu-desktop-minimal-nvl" || added["default"] != true || added["path"] != "minimal.en.nvl.squashfs" {
		t.Fatalf("added source = %v", added)
	}
	if _, ok := added["preinstalled_langs"]; ok {
		t.Error("the new source must not list preinstalled_langs: the installer would append a language to the layer name")
	}
	variations, _ := added["variations"].(map[string]any)
	if len(variations) != 1 {
		t.Fatalf("variations = %v, want only the one the layer extends", added["variations"])
	}
	if v, _ := variations["minimal"].(map[string]any); v["path"] != "minimal.en.nvl.squashfs" {
		t.Fatalf("variation = %v", variations)
	}
	if added["type"] != "fsimage-layered" || added["variant"] != "desktop" {
		t.Errorf("fields of the base source were not carried over: %v", added)
	}
	if name, _ := added["name"].(map[string]any); !strings.HasSuffix(name["en"].(string), "(nvl)") {
		t.Errorf("name = %v, want the layer name appended", added["name"])
	}
}

func TestAddOverlaySourceServerKeepsKernelWhenNoneRequested(t *testing.T) {
	t.Parallel()
	c := loadInstallSources(t, "server-install-sources.yaml")
	src, err := c.defaultSource()
	if err != nil {
		t.Fatal(err)
	}
	out, err := c.addOverlaySource(src, "ubuntu-server-minimal.ubuntu-server.ict.squashfs", "ict", "")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Kernel  struct{ Default string }
		Sources []map[string]any
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Kernel.Default != "linux-generic" {
		t.Errorf("kernel.default = %q, want it untouched", doc.Kernel.Default)
	}
	added := doc.Sources[len(doc.Sources)-1]
	if _, ok := added["variations"]; ok {
		t.Error("a source without variations must not gain one")
	}
	if added["path"] != "ubuntu-server-minimal.ubuntu-server.ict.squashfs" {
		t.Errorf("path = %v", added["path"])
	}
}

func TestAddOverlaySourceRejectsDuplicate(t *testing.T) {
	t.Parallel()
	c := loadInstallSources(t, "server-install-sources.yaml")
	src, err := c.defaultSource()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.addOverlaySource(src, "x.squashfs", "ict", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.addOverlaySource(src, "x.squashfs", "ict", ""); err == nil || !strings.Contains(err.Error(), "already has a source") {
		t.Fatalf("adding the same layer twice must fail, got %v", err)
	}
}

// Ubuntu 24.04 writes install-sources.yaml as the list of sources itself, with no
// "version" or catalog-level "kernel".
func TestUbuntu24CatalogIsAList(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		file, id, path, variant string
	}{
		{"server24-install-sources.yaml", "ubuntu-server", "ubuntu-server-minimal.ubuntu-server.squashfs", "server"},
		{"desktop24-install-sources.yaml", "ubuntu-desktop-minimal", "minimal.squashfs", "desktop"},
	} {
		src, err := loadInstallSources(t, tc.file).defaultSource()
		if err != nil {
			t.Fatalf("%s: %v", tc.file, err)
		}
		if src.ID != tc.id || src.Path != tc.path || src.Variant != tc.variant {
			t.Errorf("%s: default source = %+v, want %s / %s / %s", tc.file, src, tc.id, tc.path, tc.variant)
		}
	}
}

func TestAddOverlaySourceKeepsTheUbuntu24ListForm(t *testing.T) {
	t.Parallel()
	c := loadInstallSources(t, "server24-install-sources.yaml")
	src, err := c.defaultSource()
	if err != nil {
		t.Fatal(err)
	}
	out, err := c.addOverlaySource(src, "ubuntu-server-minimal.ubuntu-server.ict.squashfs", "ict", "linux-image-7.3-intel")
	if err != nil {
		t.Fatal(err)
	}
	var list []struct {
		ID      string `yaml:"id"`
		Default bool   `yaml:"default"`
		Path    string `yaml:"path"`
	}
	if err := yaml.Unmarshal(out, &list); err != nil {
		t.Fatalf("the output must still be a list of sources: %v\n%s", err, out)
	}
	if len(list) != 1 {
		t.Fatalf("got %d sources, want only the overlay's:\n%s", len(list), out)
	}
	if last := list[0]; last.ID != "ubuntu-server-ict" || !last.Default || last.Path != "ubuntu-server-minimal.ubuntu-server.ict.squashfs" {
		t.Errorf("overlay source = %+v", last)
	}
	// There is no catalog-level kernel to set; the kernel is chosen by autoinstall.yaml.
	if strings.Contains(string(out), "linux-image-7.3-intel") {
		t.Errorf("a kernel must not be written into a list-form catalog:\n%s", out)
	}
}

func TestSelectSourceEmptyMeansTheDefault(t *testing.T) {
	t.Parallel()
	c := loadInstallSources(t, "desktop-install-sources.yaml")
	def, err := c.defaultSource()
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.selectSource("")
	if err != nil || got.ID != def.ID {
		t.Fatalf("selectSource(\"\") = %+v, %v; want the default %q", got, err, def.ID)
	}
}

func TestSelectSourceByIDPicksANonDefaultSource(t *testing.T) {
	t.Parallel()
	c := loadInstallSources(t, "desktop-install-sources.yaml")
	src, err := c.selectSource("ubuntu-desktop")
	if err != nil {
		t.Fatal(err)
	}
	// The catalog lists enhanced-secureboot before standard; the default is the
	// variation whose layer is the source's own path.
	if src.ID != "ubuntu-desktop" || src.Path != "minimal.standard.squashfs" ||
		src.Variation != "standard" || src.Variant != "desktop" {
		t.Fatalf("source = %+v, want the full desktop on its standard variation, not enhanced-secureboot", src)
	}
	// The overlay source is derived from the chosen base, not from the default.
	out, err := c.addOverlaySource(src, "minimal.standard.en.ict.squashfs", "ict", "")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct{ Sources []map[string]any }
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Sources) != 1 || doc.Sources[0]["id"] != "ubuntu-desktop-ict" {
		t.Fatalf("sources = %v, want only ubuntu-desktop-ict", doc.Sources)
	}
}

func TestSelectSourceUnknownIDListsWhatTheISOOffers(t *testing.T) {
	t.Parallel()
	_, err := loadInstallSources(t, "server-install-sources.yaml").selectSource("nope")
	if err == nil {
		t.Fatal("an unknown source id must be an error")
	}
	for _, want := range []string{`"nope"`, "ubuntu-server-minimal (fsimage)", "ubuntu-server (fsimage-layered)", "overlayPolicy.iso.source"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}

func TestSelectSourceRefusesAPlainImageSource(t *testing.T) {
	t.Parallel()
	_, err := loadInstallSources(t, "server-install-sources.yaml").selectSource("ubuntu-server-minimal")
	if err == nil || !strings.Contains(err.Error(), "fsimage-layered") {
		t.Fatalf("a source that is not layered cannot be a base, got %v", err)
	}
}

func TestDefaultVariationIsTheOneWhoseLayerIsTheSourcesOwnPath(t *testing.T) {
	t.Parallel()
	node := func(doc string) *yaml.Node {
		var n yaml.Node
		if err := yaml.Unmarshal([]byte(doc), &n); err != nil {
			t.Fatal(err)
		}
		return n.Content[0]
	}
	for name, tc := range map[string]struct{ doc, path, variation string }{
		"own path matches the second variation": {
			"path: a.squashfs\nvariations:\n  secure:\n    path: a.secure.squashfs\n  standard:\n    path: a.squashfs\n",
			"a.squashfs", "standard"},
		"own path matches the first variation": {
			"path: m.squashfs\nvariations:\n  minimal:\n    path: m.squashfs\n  secure:\n    path: m.secure.squashfs\n",
			"m.squashfs", "minimal"},
		"no variation matches: the first one": {
			"path: x.squashfs\nvariations:\n  one:\n    path: x.one.squashfs\n  two:\n    path: x.two.squashfs\n",
			"x.one.squashfs", "one"},
		"no variations: the source's path": {"path: only.squashfs\n", "only.squashfs", ""},
	} {
		path, variation := defaultVariationPath(node(tc.doc))
		if path != tc.path || variation != tc.variation {
			t.Errorf("%s: got %q / %q, want %q / %q", name, path, variation, tc.path, tc.variation)
		}
	}
}
