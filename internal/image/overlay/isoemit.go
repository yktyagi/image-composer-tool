package overlay

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/open-edge-platform/image-composer-tool/internal/utils/shell"
)

// Producing the output ISO: the overlay's upper directory becomes a squashfs layer,
// and the ISO is written again from the original's files plus the staged additions.
// The original's boot setup (BIOS and UEFI El Torito entries, the hybrid MBR/GPT
// and its appended EFI partition) is replayed from what xorriso reports for the
// original, so the new ISO boots from a CD and from a USB stick as the original does.

// Seams over the impure tools, so the build orchestration is unit-testable.
var (
	isoSquashFn = squashLayer
	isoRepackFn = repackISO
)

// squashLayer writes the directory srcDir as a squashfs image. Ownership and
// extended attributes are kept: the upper directory holds overlayfs whiteouts and
// opaque-directory markers that hide files of the layers below it.
func squashLayer(srcDir, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(dst), err)
	}
	cmd := fmt.Sprintf("mksquashfs %s %s -comp xz -noappend -no-progress", shell.QuoteArg(srcDir), shell.QuoteArg(dst))
	if _, err := shell.ExecCmd(cmd, true, shell.HostPath, nil); err != nil {
		return fmt.Errorf("build the overlay layer: %w", err)
	}
	return nil
}

// isoBootRecipe returns, as separate arguments, the xorriso options that recreate
// the boot setup of the ISO at isoPath.
func isoBootRecipe(isoPath string) ([]string, error) {
	if strings.ContainsAny(isoPath, ":\n'") {
		return nil, fmt.Errorf("the ISO path %q has a character the boot recipe cannot carry (: or ')", isoPath)
	}
	out, err := shell.ExecCmd("xorriso -indev "+shell.QuoteArg(isoPath)+" -report_el_torito as_mkisofs", false, shell.HostPath, nil)
	if err != nil {
		return nil, fmt.Errorf("read the boot setup of %s: %w", filepath.Base(isoPath), err)
	}
	// The recipe is the lines of options; xorriso's own notes are the other lines.
	var recipe []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "-") {
			recipe = append(recipe, line)
		}
	}
	words, err := splitShellWords(strings.Join(recipe, "\n"))
	if err != nil {
		return nil, fmt.Errorf("read the boot setup of %s: %w", filepath.Base(isoPath), err)
	}
	args := make([]string, 0, len(words))
	for _, w := range words {
		// A fixed date would make the new ISO claim the original's build time.
		if strings.HasPrefix(w, "--modification-date=") {
			continue
		}
		args = append(args, w)
	}
	hasBoot := false
	for _, a := range args {
		hasBoot = hasBoot || a == "-b" || a == "-e"
	}
	if !hasBoot {
		return nil, fmt.Errorf("%s has no El Torito boot image, so it is not a bootable installer ISO", filepath.Base(isoPath))
	}
	return args, nil
}

// repackISO writes the ISO out from the tree at treeDir, with the boot setup of
// the ISO at origISO.
func repackISO(origISO, treeDir, out string) error {
	recipe, err := isoBootRecipe(origISO)
	if err != nil {
		return err
	}
	args := append([]string{"-as", "mkisofs"}, recipe...)
	args = append(args, "-r", "-J", "-joliet-long", "-l", "-o", out, treeDir)
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shell.QuoteArg(a)
	}
	if _, err := shell.ExecCmd("xorriso "+strings.Join(quoted, " "), true, shell.HostPath, nil); err != nil {
		return fmt.Errorf("write the ISO: %w", err)
	}
	return nil
}

// splitShellWords splits text the way a POSIX shell splits a command line into
// words, for the quoting xorriso uses (single quotes, with '"'"' for a quote). It
// does no expansion of any kind.
func splitShellWords(text string) ([]string, error) {
	var words []string
	var cur strings.Builder
	inWord := false
	var quote rune
	runes := []rune(text)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote != 0:
			cur.WriteRune(r)
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case r == '\\' && i+1 < len(runes):
			i++
			cur.WriteRune(runes[i])
			inWord = true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote in %q", text)
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, nil
}
