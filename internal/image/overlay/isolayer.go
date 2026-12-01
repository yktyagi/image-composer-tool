package overlay

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
)

// Files and file content an ISO overlay adds around the package pool: the apt
// source that trusts the re-signed pool, the GRUB settings, and the autoinstall
// document that tells the installer which kernel and packages to install from it.

const (
	isoCdromSourcesRel = "etc/apt/sources.list.d/cdrom.sources"
	// isoTrustedKeyRel is where the pool's public key goes on an ISO that ships no
	// cdrom.sources (Ubuntu 24.04). That installer writes its own source for the pool
	// without a Signed-By, so apt checks it against the keys in trusted.gpg.d.
	isoTrustedKeyRel  = "etc/apt/trusted.gpg.d/ict-overlay-iso.asc"
	isoGrubDropInRel  = "etc/default/grub.d/99-ict-overlay.cfg"
	isoAutoinstallRel = "autoinstall.yaml"
	isoMD5SumsRel     = "md5sum.txt"
)

// cdromSourcesWithKey returns the pool's apt source, as the ISO ships it, with its
// Signed-By key replaced by key. Every other field is kept.
func cdromSourcesWithKey(existing, key string) string {
	signedBy := "Signed-By:\n" + indentKey(key)
	var out []string
	skipping := false
	for _, line := range strings.Split(strings.TrimRight(existing, "\n"), "\n") {
		if line != "" && line[0] != ' ' && line[0] != '\t' {
			skipping = strings.HasPrefix(line, "Signed-By:")
		}
		if !skipping {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n") + "\n" + signedBy
}

// indentKey formats an armored key as the continuation lines of a deb822 field: a
// leading space, and " ." for an empty line.
func indentKey(key string) string {
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimRight(key, "\n"), "\n") {
		if strings.HasPrefix(line, "Version:") || strings.HasPrefix(line, "Comment:") {
			continue
		}
		if line == "" {
			b.WriteString(" .\n")
			continue
		}
		b.WriteString(" " + line + "\n")
	}
	return b.String()
}

// suiteFromCdromSources reads the Suites field of a cdrom.sources file.
func suiteFromCdromSources(content string) string {
	for _, line := range strings.Split(content, "\n") {
		if rest, ok := strings.CutPrefix(line, "Suites:"); ok {
			if f := strings.Fields(rest); len(f) > 0 {
				return f[0]
			}
		}
	}
	return ""
}

// poolSuite finds the apt suite of the ISO's pool: the one its cdrom.sources names,
// else the only suite under dists/.
func poolSuite(isoRoot, cdromSources string) (string, error) {
	if s := suiteFromCdromSources(cdromSources); s != "" {
		return s, nil
	}
	// dists/stable and dists/unstable are links to the real suite; count suites only.
	entries, err := os.ReadDir(filepath.Join(isoRoot, "dists"))
	if err != nil {
		return "", fmt.Errorf("cannot tell which apt suite the ISO's pool serves: no cdrom.sources and no dists/: %w", err)
	}
	var suites []string
	for _, e := range entries {
		if e.Type()&fs.ModeSymlink != 0 || !e.IsDir() {
			continue
		}
		if _, serr := os.Stat(filepath.Join(isoRoot, "dists", e.Name(), "Release")); serr == nil {
			suites = append(suites, e.Name())
		}
	}
	if len(suites) != 1 {
		return "", fmt.Errorf("cannot tell which apt suite the ISO's pool serves: no cdrom.sources and %d suites under dists/ (%s)", len(suites), strings.Join(suites, ", "))
	}
	return suites[0], nil
}

// grubDropIn renders the GRUB settings of overlayPolicy as a drop-in that
// grub-mkconfig sources after /etc/default/grub. It returns "" when the policy sets
// neither. The values were validated to hold no shell metacharacters.
func grubDropIn(policy *config.OverlayPolicy) string {
	if policy == nil || (policy.KernelCmdline == "" && policy.GrubDefault == "") {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Written by image-composer-tool for the ISO overlay.\n")
	if policy.KernelCmdline != "" {
		fmt.Fprintf(&b, "GRUB_CMDLINE_LINUX=\"%s\"\n", policy.KernelCmdline)
	}
	if policy.GrubDefault != "" {
		fmt.Fprintf(&b, "GRUB_DEFAULT=\"%s\"\n", policy.GrubDefault)
	}
	return b.String()
}

// autoinstallDoc is the part of the installer's autoinstall file an ISO overlay
// owns: which source to install, which kernel, and the packages to add from the
// pool.
type autoinstallDoc struct {
	Version  int                `yaml:"version"`
	Source   autoinstallSource  `yaml:"source"`
	Kernel   *autoinstallKernel `yaml:"kernel,omitempty"`
	Packages []string           `yaml:"packages,omitempty"`
	// Interactive makes the installer ask for every setting this file does not
	// give. See renderAutoinstall.
	Interactive []string `yaml:"interactive-sections,omitempty"`
}

type autoinstallSource struct {
	ID string `yaml:"id"`
}

type autoinstallKernel struct {
	Package string `yaml:"package"`
}

// renderAutoinstall writes /autoinstall.yaml. The live-server installer reads that
// file as a complete, unattended configuration and stops with "neither identity nor
// user-data provided" when it is partial; the desktop installer only takes the
// settings it finds. With interactive set (server sources), every section is marked
// interactive, so the server installer asks for what the file does not give, as the
// desktop installer does, and still installs the source, kernel and packages named.
func renderAutoinstall(sourceID, kernelPkg string, packages []string, interactive bool) ([]byte, error) {
	doc := autoinstallDoc{Version: 1, Source: autoinstallSource{ID: sourceID}, Packages: packages}
	if interactive {
		doc.Interactive = []string{"*"}
	}
	if kernelPkg != "" {
		doc.Kernel = &autoinstallKernel{Package: kernelPkg}
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("encode autoinstall.yaml: %w", err)
	}
	return out, nil
}

// poolInstallSet works out what the installer installs from the pool. kernel is
// the resolved name of the replacement kernel, and packages are the requested
// packages as exact "name=version" pins, so the installer picks the version the
// overlay resolved even where the pool carries another. Dependencies are left to
// apt: the pool holds everything the plan needs.
func poolInstallSet(template *config.ImageTemplate, plan *ResolutionPlan) (kernel string, packages []string) {
	if rk := template.OverlayPolicy; rk != nil && rk.ReplaceKernel != nil {
		kernel = resolvedPackageName(strings.TrimSpace(rk.ReplaceKernel.Package), plan.ToInstall)
	}
	seen := map[string]bool{}
	for _, token := range plan.Seed {
		for _, rp := range matchRequested(token, plan.ToInstall) {
			if rp.Name == kernel || seen[rp.Name] {
				continue
			}
			seen[rp.Name] = true
			packages = append(packages, rp.Name+"="+rp.Version)
		}
	}
	sort.Strings(packages)
	return kernel, packages
}

// matchRequested returns the packages to install that a request token names: by
// name, or by glob when the token has wildcards.
func matchRequested(token string, toInstall []ResolvedPackage) []ResolvedPackage {
	base := requestedBaseName(PackageManagerAPT, token)
	var out []ResolvedPackage
	for _, rp := range toInstall {
		if rp.Name == base {
			out = append(out, rp)
		} else if strings.ContainsAny(base, "*?[") {
			if ok, err := path.Match(base, rp.Name); err == nil && ok {
				out = append(out, rp)
			}
		}
	}
	return out
}

// resolvedPackageName resolves a kernel package request (a name or glob) to the
// concrete package the plan installs, or "" when it is not being installed.
func resolvedPackageName(request string, toInstall []ResolvedPackage) string {
	matches := matchRequested(request, toInstall)
	if len(matches) == 0 {
		return ""
	}
	names := make([]string, len(matches))
	for i, m := range matches {
		names[i] = m.Name
	}
	sort.Strings(names)
	return names[0]
}

// updateMD5Sums returns md5sum.txt updated for the staged files: an entry per file
// is replaced when the ISO lists it and appended when it does not. rels are the
// files' paths relative to stage. The installer's "check disc" and tools such as
// casper-md5check read this file, so it has to stay true to the media.
func updateMD5Sums(existing []byte, stage string, rels []string) ([]byte, error) {
	lines := strings.Split(strings.TrimRight(string(existing), "\n"), "\n")
	index := map[string]int{}
	for i, l := range lines {
		if _, name, ok := strings.Cut(l, "  "); ok {
			index[name] = i
		}
	}
	sort.Strings(rels)
	for _, rel := range rels {
		sum, err := fileMD5(filepath.Join(stage, rel))
		if err != nil {
			return nil, fmt.Errorf("checksum %s: %w", rel, err)
		}
		entry := sum + "  ./" + rel
		if i, ok := index["./"+rel]; ok {
			lines[i] = entry
		} else {
			lines = append(lines, entry)
		}
	}
	return []byte(strings.Join(lines, "\n") + "\n"), nil
}

// fileMD5 streams the file, so the layer and the pool debs are not held in memory.
func fileMD5(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
