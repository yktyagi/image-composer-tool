package overlay

import (
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/open-edge-platform/image-composer-tool/internal/utils/shell"
)

// The Ubuntu installer ships a package pool on the media: an apt repository under
// /pool and /dists that the installer (and, on 26.04, the installed system's
// cdrom.sources) uses to install the kernel and other packages without a network.
// An ISO overlay in pool mode adds its resolved packages to that repository. Only
// the packages and the metadata that changes are written, into a staging tree that
// is merged over the ISO when the new ISO is built.

const (
	poolComponent    = "main"
	poolArchDir      = "binary-amd64"
	poolIndexRelPath = poolComponent + "/" + poolArchDir + "/Packages"
)

// debControlFn reads a deb's control file; it is a seam so pool staging is
// unit-testable without dpkg-deb.
var debControlFn = debControl

// poolDeb is one package to add to the pool.
type poolDeb struct {
	pkg  ResolvedPackage
	path string // the downloaded .deb on the host
}

// isoPool stages additions to an ISO's package pool.
type isoPool struct {
	isoRoot string // the mounted ISO, read for the existing metadata
	stage   string // staging tree the changes are written to
	suite   string // the apt suite the pool serves, e.g. resolute
}

// poolDebsFromPlan pairs every package the plan installs with its downloaded file.
func poolDebsFromPlan(plan *ResolutionPlan) ([]poolDeb, error) {
	items, err := planInstalls(plan)
	if err != nil {
		return nil, err
	}
	out := make([]poolDeb, 0, len(items))
	for _, it := range items {
		out = append(out, poolDeb{pkg: it.pkg, path: filepath.Join(plan.DownloadDir, it.artifact)})
	}
	return out, nil
}

// add copies the packages into the staging tree, appends their stanzas to the
// suite's Packages index, and refreshes the Release file's checksums. It returns
// the staging-relative paths of every file it wrote, and the packages skipped
// because the pool already carries that exact version.
func (p *isoPool) add(debs []poolDeb) (written, skipped []string, err error) {
	indexPath := filepath.Join("dists", p.suite, poolIndexRelPath)
	index, hadPlain, err := readPoolIndex(filepath.Join(p.isoRoot, indexPath))
	if err != nil {
		return nil, nil, fmt.Errorf("read the pool index %s: %w", indexPath, err)
	}
	have := packagesInIndex(index)

	var stanzas bytes.Buffer
	for _, d := range debs {
		key := packageKey(d.pkg.Name, d.pkg.Version, d.pkg.Arch)
		if have[key] {
			skipped = append(skipped, d.pkg.Name+"="+d.pkg.Version)
			continue
		}
		stanza, rel, serr := p.stagePackage(d)
		if serr != nil {
			return nil, nil, serr
		}
		stanzas.WriteString(stanza)
		written = append(written, rel)
	}
	if stanzas.Len() == 0 {
		return written, skipped, nil
	}
	meta, err := p.writeIndex(index, stanzas.Bytes(), hadPlain)
	if err != nil {
		return nil, nil, err
	}
	return append(written, meta...), skipped, nil
}

// stagePackage copies one deb into the pool tree and returns its Packages stanza
// and its staging-relative path.
func (p *isoPool) stagePackage(d poolDeb) (stanza, rel string, err error) {
	control, err := debControlFn(d.path)
	if err != nil {
		return "", "", err
	}
	md5sum, sha, size, err := debChecksums(d.path)
	if err != nil {
		return "", "", err
	}
	rel = poolPath(d.pkg.Name, filepath.Base(d.path))
	dst := filepath.Join(p.stage, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", "", fmt.Errorf("create the pool directory for %s: %w", d.pkg.Name, err)
	}
	if err := copyLocalFile(d.path, dst); err != nil {
		return "", "", fmt.Errorf("copy %s into the pool: %w", filepath.Base(d.path), err)
	}
	return packagesStanza(control, rel, size, md5sum, sha), rel, nil
}

// maxPoolIndexSize caps an index read from the ISO, compressed or not.
const maxPoolIndexSize = 1 << 30

// readPoolIndex reads the Packages index at path. Ubuntu 26.04 media carry both the
// plain file and its gzip; 24.04 media carry only the gzip. It reports whether the
// plain file exists, so the overlay keeps the same set of files.
func readPoolIndex(path string) (index []byte, hadPlain bool, err error) {
	data, err := os.ReadFile(path)
	if err == nil {
		return data, true, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, false, err
	}
	f, gzErr := os.Open(path + ".gz")
	if gzErr != nil {
		return nil, false, err
	}
	defer f.Close()
	zr, gzErr := gzip.NewReader(f)
	if gzErr != nil {
		return nil, false, fmt.Errorf("read %s.gz: %w", path, gzErr)
	}
	defer zr.Close()
	data, gzErr = io.ReadAll(io.LimitReader(zr, maxPoolIndexSize+1))
	if gzErr != nil {
		return nil, false, fmt.Errorf("read %s.gz: %w", path, gzErr)
	}
	if len(data) > maxPoolIndexSize {
		return nil, false, fmt.Errorf("%s.gz is larger than %d bytes uncompressed", path, maxPoolIndexSize)
	}
	return data, false, nil
}

// writeIndex writes the extended Packages index (only when the ISO has the plain
// file) and its gzip, then the Release file with refreshed checksums, and returns
// their staging-relative paths.
func (p *isoPool) writeIndex(index, stanzas []byte, writePlain bool) ([]string, error) {
	merged := append(bytes.TrimRight(index, "\n"), '\n', '\n')
	merged = append(merged, stanzas...)
	var gz bytes.Buffer
	zw, err := gzip.NewWriterLevel(&gz, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(merged); err != nil {
		return nil, fmt.Errorf("compress the pool index: %w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("compress the pool index: %w", err)
	}

	suiteDir := filepath.Join("dists", p.suite)
	release, err := os.ReadFile(filepath.Join(p.isoRoot, suiteDir, "Release"))
	if err != nil {
		return nil, fmt.Errorf("read the pool Release file: %w", err)
	}
	// The Release file lists the plain index even on media that do not carry it
	// (24.04); its entry is refreshed too, so none is left stale.
	hashes := map[string][]byte{poolIndexRelPath + ".gz": gz.Bytes()}
	if writePlain || releaseLists(string(release), poolIndexRelPath) {
		hashes[poolIndexRelPath] = merged
	}
	newRelease, err := updateReleaseHashes(string(release), hashes)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{
		filepath.Join(suiteDir, poolIndexRelPath+".gz"): gz.Bytes(),
		filepath.Join(suiteDir, "Release"):              []byte(newRelease),
	}
	if writePlain {
		files[filepath.Join(suiteDir, poolIndexRelPath)] = merged
	}
	rels := make([]string, 0, len(files))
	for rel, data := range files {
		if err := writeStaged(p.stage, rel, data); err != nil {
			return nil, err
		}
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	return rels, nil
}

// writeStaged writes data to rel under stage, creating directories.
func writeStaged(stage, rel string, data []byte) error {
	dst := filepath.Join(stage, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(dst), err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", rel, err)
	}
	return nil
}

// debControl returns the control file of a deb.
func debControl(debPath string) (string, error) {
	out, err := shell.ExecCmd("dpkg-deb -f "+shell.QuoteArg(debPath), false, shell.HostPath, nil)
	if err != nil {
		return "", fmt.Errorf("read the control file of %s: %w", filepath.Base(debPath), err)
	}
	return out, nil
}

// debChecksums returns the MD5, SHA-256 and size of a file.
func debChecksums(file string) (md5hex, sha256hex string, size int64, err error) {
	f, err := os.Open(file)
	if err != nil {
		return "", "", 0, fmt.Errorf("read %s: %w", filepath.Base(file), err)
	}
	defer f.Close()
	// MD5 is only the legacy "MD5sum" field of a Packages stanza, not a trust anchor.
	m, s := md5.New(), sha256.New()
	size, err = io.Copy(io.MultiWriter(m, s), f)
	if err != nil {
		return "", "", 0, fmt.Errorf("read %s: %w", filepath.Base(file), err)
	}
	return hex.EncodeToString(m.Sum(nil)), hex.EncodeToString(s.Sum(nil)), size, nil
}

var packagesStanzaOwnFields = map[string]bool{"filename": true, "size": true, "md5sum": true, "sha1": true, "sha256": true, "sha512": true}

// packagesStanza turns a deb's control file into a Packages index stanza: the
// control fields, minus any the index owns, plus where the file is and how to
// check it. The stanza ends with a blank line.
func packagesStanza(control, filename string, size int64, md5hex, sha256hex string) string {
	var b strings.Builder
	skipping := false
	for _, line := range strings.Split(strings.TrimRight(control, "\n"), "\n") {
		if line == "" {
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			name, _, _ := strings.Cut(line, ":")
			skipping = packagesStanzaOwnFields[strings.ToLower(name)]
		}
		if !skipping {
			b.WriteString(line + "\n")
		}
	}
	fmt.Fprintf(&b, "Filename: %s\nSize: %d\nMD5sum: %s\nSHA256: %s\n\n", filename, size, md5hex, sha256hex)
	return b.String()
}

func packageKey(name, version, arch string) string { return name + "|" + version + "|" + arch }

// packagesInIndex lists the name, version and architecture of every stanza.
func packagesInIndex(index []byte) map[string]bool {
	out := map[string]bool{}
	for _, stanza := range strings.Split(string(index), "\n\n") {
		var name, version, arch string
		for _, line := range strings.Split(stanza, "\n") {
			switch {
			case strings.HasPrefix(line, "Package: "):
				name = strings.TrimSpace(line[len("Package: "):])
			case strings.HasPrefix(line, "Version: "):
				version = strings.TrimSpace(line[len("Version: "):])
			case strings.HasPrefix(line, "Architecture: "):
				arch = strings.TrimSpace(line[len("Architecture: "):])
			}
		}
		if name != "" {
			out[packageKey(name, version, arch)] = true
		}
	}
	return out
}

// poolPath is where a package file goes in the pool: pool/main/<prefix>/<name>/,
// with the prefix the first letter, or "lib" and the letter for library names,
// as in an Ubuntu archive.
func poolPath(name, file string) string {
	prefix := name[:1]
	if strings.HasPrefix(name, "lib") && len(name) > 3 {
		prefix = name[:4]
	}
	return filepath.ToSlash(filepath.Join("pool", poolComponent, prefix, name, file))
}

// releaseHashFields maps a Release checksum block to its hash. The legacy MD5 and
// SHA-1 blocks are refreshed only so they do not go stale beside the SHA-256 one.
var releaseHashFields = map[string]func() hash.Hash{
	"MD5Sum": md5.New,
	"SHA1":   sha1.New,
	"SHA256": sha256.New,
	"SHA512": sha512.New,
}

var releaseEntryPattern = regexp.MustCompile(`^ ([0-9a-f]+) +[0-9]+ (\S+)$`)

// releaseLists reports whether a checksum block of the Release file has an entry
// for path.
func releaseLists(release, path string) bool {
	for _, line := range strings.Split(release, "\n") {
		if m := releaseEntryPattern.FindStringSubmatch(line); m != nil && m[2] == path {
			return true
		}
	}
	return false
}

// updateReleaseHashes rewrites, in every checksum block of a Release file, the
// entries of the given index files (keyed by their path relative to the suite).
// Each file must appear in at least one block, or apt would reject the new index.
func updateReleaseHashes(release string, files map[string][]byte) (string, error) {
	lines := strings.Split(release, "\n")
	var newHash func() hash.Hash
	seen := map[string]bool{}
	for i, line := range lines {
		if line != "" && line[0] != ' ' {
			field, _, _ := strings.Cut(line, ":")
			newHash = releaseHashFields[field]
			continue
		}
		m := releaseEntryPattern.FindStringSubmatch(line)
		if newHash == nil || m == nil {
			continue
		}
		data, ok := files[m[2]]
		if !ok {
			continue
		}
		h := newHash()
		h.Write(data)
		lines[i] = fmt.Sprintf(" %s %16d %s", hex.EncodeToString(h.Sum(nil)), len(data), m[2])
		seen[m[2]] = true
	}
	for path := range files {
		if !seen[path] {
			return "", fmt.Errorf("the pool Release file does not list %s", path)
		}
	}
	return strings.Join(lines, "\n"), nil
}
