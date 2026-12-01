package overlay

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// The Ubuntu installer describes the root filesystems an installer ISO can install
// in casper/install-sources.yaml. Each source names a layered squashfs: the
// installer builds the stack from the dots in the file name (minimal.standard.en
// is minimal, then minimal.standard, then minimal.standard.en) and copies the
// merged result to the target disk. An ISO overlay adds one more layer to that
// stack and registers it as a new default source, so the file is edited as a
// yaml.Node tree to keep every field it does not know about.

const (
	isoLayerExt            = ".squashfs"
	isoNoLanguagesLayer    = "no-languages"
	isoPreferredLanguage   = "en"
	isoSourceFieldDefault  = "default"
	isoSourceFieldID       = "id"
	isoSourceFieldName     = "name"
	isoSourceFieldPath     = "path"
	isoSourceFieldSize     = "size"
	isoSourceFieldLangs    = "preinstalled_langs"
	isoSourceFieldVariants = "variations"
	isoSourceFieldType     = "type"
	isoSourceFieldVariant  = "variant"

	// isoServerVariant is the variant of the live-server installer's sources.
	isoServerVariant = "server"

	// isoLayeredSourceType is the only source type whose root filesystem the
	// installer builds from the dotted prefixes of the layer name.
	isoLayeredSourceType = "fsimage-layered"
)

// installSources is a parsed casper/install-sources.yaml. Ubuntu 26.04 writes a
// mapping with "version", "kernel" and "sources"; Ubuntu 24.04 writes the list of
// sources itself and has no catalog-level kernel.
type installSources struct {
	root    *yaml.Node // top-level mapping, or the sources sequence (24.04)
	sources *yaml.Node // the sources sequence
}

// isoSource is the source the installer picks by default, and the layer stack it
// resolves to.
type isoSource struct {
	ID        string
	Type      string   // the installer's source type; only fsimage-layered is supported
	Variant   string   // the installer's variant, e.g. server; empty when the source names none
	Path      string   // layer file of the first variation, e.g. minimal.standard.squashfs
	Variation string   // name of that variation; empty when the source has none
	Langs     []string // preinstalled_langs; empty when the source has no language layers
	node      *yaml.Node
}

func parseInstallSources(data []byte) (*installSources, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse install-sources.yaml: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return nil, fmt.Errorf("parse install-sources.yaml: not a single YAML document")
	}
	root := doc.Content[0]
	var sources *yaml.Node
	switch root.Kind {
	case yaml.MappingNode:
		sources = yamlMapGet(root, "sources")
	case yaml.SequenceNode:
		sources = root
	default:
		return nil, fmt.Errorf("parse install-sources.yaml: top level is neither a mapping nor a list of sources")
	}
	if sources == nil || sources.Kind != yaml.SequenceNode || len(sources.Content) == 0 {
		return nil, fmt.Errorf("parse install-sources.yaml: no sources listed")
	}
	return &installSources{root: root, sources: sources}, nil
}

// defaultSource mirrors the installer's choice: the last source marked default,
// or the first source when none is.
func (c *installSources) defaultSource() (*isoSource, error) {
	chosen := c.sources.Content[0]
	for _, n := range c.sources.Content {
		if v := yamlMapGet(n, isoSourceFieldDefault); v != nil && v.Value == "true" {
			chosen = n
		}
	}
	return sourceFromNode(chosen)
}

// selectSource returns the source with the given id, or the installer's default
// source when id is empty. It is the base the overlay layer is stacked on.
func (c *installSources) selectSource(id string) (*isoSource, error) {
	if id == "" {
		return c.defaultSource()
	}
	var offered []string
	for _, n := range c.sources.Content {
		sid := ""
		if v := yamlMapGet(n, isoSourceFieldID); v != nil {
			sid = v.Value
		}
		if sid == id {
			return sourceFromNode(n)
		}
		t := ""
		if v := yamlMapGet(n, isoSourceFieldType); v != nil {
			t = v.Value
		}
		offered = append(offered, fmt.Sprintf("%s (%s)", sid, t))
	}
	return nil, fmt.Errorf("overlayPolicy.iso.source %q is not a source of this ISO; it offers: %s", id, strings.Join(offered, ", "))
}

// sourceFromNode reads one source of the catalog and checks that the overlay can be
// built on it.
func sourceFromNode(chosen *yaml.Node) (*isoSource, error) {
	src := &isoSource{node: chosen}
	if id := yamlMapGet(chosen, isoSourceFieldID); id != nil {
		src.ID = id.Value
	}
	if t := yamlMapGet(chosen, isoSourceFieldType); t != nil {
		src.Type = t.Value
	}
	if v := yamlMapGet(chosen, isoSourceFieldVariant); v != nil {
		src.Variant = v.Value
	}
	// A plain image source is extracted as one file. The overlay layer would then be
	// the whole root filesystem of the installed system, and nothing would say so.
	if src.Type != isoLayeredSourceType {
		return nil, fmt.Errorf("install-sources.yaml: the source %q has type %q; only %q sources (layers stacked by their dotted names) are supported",
			src.ID, src.Type, isoLayeredSourceType)
	}
	src.Path, src.Variation = defaultVariationPath(chosen)
	if src.Path == "" {
		return nil, fmt.Errorf("install-sources.yaml: source %q has no layer path", src.ID)
	}
	if langs := yamlMapGet(chosen, isoSourceFieldLangs); langs != nil {
		for _, l := range langs.Content {
			src.Langs = append(src.Langs, l.Value)
		}
	}
	return src, nil
}

// defaultVariationPath returns the layer the installer uses when the user picks no
// variation: the variation whose layer is the source's own "path" (the source's
// default flavour), else the first variation, else the source's own path. The first
// variation is not always the default: the full desktop lists enhanced-secureboot
// (a TPM and encrypted-disk system) before standard, whose path is the source's.
func defaultVariationPath(n *yaml.Node) (layerPath, variation string) {
	own := ""
	if p := yamlMapGet(n, isoSourceFieldPath); p != nil {
		own = p.Value
	}
	if v := yamlMapGet(n, isoSourceFieldVariants); v != nil && v.Kind == yaml.MappingNode && len(v.Content) >= 2 {
		firstPath, firstName := "", ""
		for i := 0; i+1 < len(v.Content); i += 2 {
			p := yamlMapGet(v.Content[i+1], isoSourceFieldPath)
			if p == nil {
				continue
			}
			if own != "" && p.Value == own {
				return p.Value, v.Content[i].Value
			}
			if firstPath == "" {
				firstPath, firstName = p.Value, v.Content[i].Value
			}
		}
		if firstPath != "" {
			return firstPath, firstName
		}
	}
	return own, ""
}

// stackBase returns the layer name (without extension) whose dotted prefixes form
// the stack the overlay is built on. A source with language layers resolves to the
// language the installer would append, because every layer, a language layer
// included, carries its own complete dpkg database and the topmost one wins; the
// overlay layer must therefore sit above it. layerExists reports whether a layer
// file is present on the ISO.
func (s *isoSource) stackBase(layerExists func(file string) bool) (string, error) {
	base := strings.TrimSuffix(s.Path, isoLayerExt)
	if len(s.Langs) == 0 {
		return base, nil
	}
	for _, lang := range s.languageCandidates() {
		if layerExists(base + "." + lang + isoLayerExt) {
			return base + "." + lang, nil
		}
	}
	return "", fmt.Errorf("source %q lists language layers %v but none of %s.<lang>%s is on the ISO",
		s.ID, s.Langs, base, isoLayerExt)
}

// languageCandidates orders the language layers to try: English, then the
// installer's "no languages" layer, then whatever else the source lists.
func (s *isoSource) languageCandidates() []string {
	out := []string{isoPreferredLanguage, isoNoLanguagesLayer}
	for _, l := range s.Langs {
		if l != "" && l != isoPreferredLanguage {
			out = append(out, l)
		}
	}
	return out
}

// layerStack returns the layer files, lowest first, that the installer stacks for
// a layer name given without extension.
func layerStack(base string) []string {
	parts := strings.Split(base, ".")
	out := make([]string, 0, len(parts))
	for i := range parts {
		out = append(out, strings.Join(parts[:i+1], ".")+isoLayerExt)
	}
	return out
}

// overlayLayerFile is the file name of the delta layer added on top of base.
func overlayLayerFile(base, layerName string) string {
	return base + "." + layerName + isoLayerExt
}

// addOverlaySource registers the delta layer as a new source derived from src and,
// when kernelPackage is set, makes it the catalog's default kernel. The new source
// is the only one the output catalog lists: the other sources have no overlay layer,
// so the installer would install a system the build never checked. The new source
// drops the language and secure-boot variations: the overlay layer is stacked on one
// fixed language layer, so only that one variation can follow it. It returns the
// updated file.
func (c *installSources) addOverlaySource(src *isoSource, layerFile, layerName, kernelPackage string) ([]byte, error) {
	newID := src.ID + "-" + layerName
	for _, n := range c.sources.Content {
		if id := yamlMapGet(n, isoSourceFieldID); id != nil && id.Value == newID {
			return nil, fmt.Errorf("install-sources.yaml already has a source %q", newID)
		}
	}
	entry := cloneYAMLNode(src.node)
	yamlMapSet(entry, isoSourceFieldID, yamlString(newID))
	yamlMapSet(entry, isoSourceFieldDefault, yamlBool(true))
	yamlMapSet(entry, isoSourceFieldPath, yamlString(layerFile))
	yamlMapDelete(entry, isoSourceFieldLangs)
	if name := yamlMapGet(entry, isoSourceFieldName); name != nil && name.Kind == yaml.MappingNode {
		for i := 1; i < len(name.Content); i += 2 {
			name.Content[i].Value += " (" + layerName + ")"
		}
	}
	if src.Variation != "" {
		size := yamlMapGet(entry, isoSourceFieldSize)
		variants := newYAMLMapping()
		variant := newYAMLMapping()
		yamlMapSet(variant, isoSourceFieldPath, yamlString(layerFile))
		if size != nil {
			yamlMapSet(variant, isoSourceFieldSize, cloneYAMLNode(size))
		}
		yamlMapSet(variants, src.Variation, variant)
		yamlMapSet(entry, isoSourceFieldVariants, variants)
	}
	c.sources.Content = []*yaml.Node{entry}
	if kernelPackage != "" {
		if k := yamlMapGet(c.root, "kernel"); k != nil && k.Kind == yaml.MappingNode {
			yamlMapSet(k, "default", yamlString(kernelPackage))
		}
	}
	out, err := yaml.Marshal(c.root)
	if err != nil {
		return nil, fmt.Errorf("encode install-sources.yaml: %w", err)
	}
	return out, nil
}

func yamlMapGet(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

func yamlMapSet(n *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			n.Content[i+1] = value
			return
		}
	}
	n.Content = append(n.Content, yamlString(key), value)
}

func yamlMapDelete(n *yaml.Node, key string) {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			n.Content = append(n.Content[:i], n.Content[i+2:]...)
			return
		}
	}
}

func newYAMLMapping() *yaml.Node { return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"} }

func yamlString(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v}
}

func yamlBool(v bool) *yaml.Node {
	val := "false"
	if v {
		val = "true"
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: val}
}

func cloneYAMLNode(n *yaml.Node) *yaml.Node {
	c := *n
	c.Content = make([]*yaml.Node, len(n.Content))
	for i, ch := range n.Content {
		c.Content[i] = cloneYAMLNode(ch)
	}
	return &c
}
