package overlay

import (
	"strings"
	"testing"
)

func TestSplitShellWords(t *testing.T) {
	t.Parallel()
	recipe := `-V 'Ubuntu 26.04.1 LTS amd64'
--modification-date='2026082606314300'
--grub2-mbr --interval:local_fs:0s-15s:zero_mbrpt,zero_gpt:'/data/it'"'"'s.iso'
-c '/boot.catalog'
-no-emul-boot
`
	got, err := splitShellWords(recipe)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"-V", "Ubuntu 26.04.1 LTS amd64",
		"--modification-date=2026082606314300",
		"--grub2-mbr", "--interval:local_fs:0s-15s:zero_mbrpt,zero_gpt:/data/it's.iso",
		"-c", "/boot.catalog", "-no-emul-boot",
	}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("words = %q\nwant %q", got, want)
	}
}

func TestSplitShellWordsDoesNoExpansion(t *testing.T) {
	t.Parallel()
	got, err := splitShellWords(`-V '$(touch /tmp/x) ; rm -rf /'`)
	if err != nil || len(got) != 2 || got[1] != "$(touch /tmp/x) ; rm -rf /" {
		t.Fatalf("words = %q, err = %v", got, err)
	}
}

func TestSplitShellWordsRejectsAnUnterminatedQuote(t *testing.T) {
	t.Parallel()
	if _, err := splitShellWords(`-V 'oops`); err == nil {
		t.Fatal("want an error")
	}
}

func TestIsoBootRecipeRejectsAPathItCannotCarry(t *testing.T) {
	t.Parallel()
	if _, err := isoBootRecipe("/data/a:b.iso"); err == nil {
		t.Fatal("a colon would end the interval path of the recipe")
	}
}
