package overlay

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleMountInfo = `22 1 8:1 / / rw - ext4 /dev/sda1 rw
40 22 7:0 / /work/b/iso-session/iso ro - iso9660 /dev/loop0 ro
41 22 7:1 / /work/b/iso-session/layers/00 ro - squashfs /dev/loop1 ro
42 22 0:50 / /work/b/iso-session/root rw - overlay overlay rw
43 22 0:51 / /work/b/iso-session/with\040space rw - tmpfs tmpfs rw
44 22 0:52 / /work/b/iso-session-other rw - tmpfs tmpfs rw
45 22 0:53 / /work/b rw - tmpfs tmpfs rw
`

func TestMountsUnderListsLongestPathsFirstAndOnlyThisDirectory(t *testing.T) {
	t.Parallel()
	got := mountsUnder(sampleMountInfo, "/work/b/iso-session")
	want := []string{"/work/b/iso-session/with space", "/work/b/iso-session/layers/00", "/work/b/iso-session/root", "/work/b/iso-session/iso"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("mounts = %q, want %q (a sibling named iso-session-other and the parent /work/b must not match)", got, want)
	}
}

func stubMountTable(t *testing.T, tables ...string) *[]string {
	t.Helper()
	origRead, origUmount := readMountInfoFn, isoUmountFn
	t.Cleanup(func() { readMountInfoFn, isoUmountFn = origRead, origUmount })
	var unmounted []string
	i := 0
	readMountInfoFn = func() (string, error) {
		if i >= len(tables) {
			return tables[len(tables)-1], nil
		}
		i++
		return tables[i-1], nil
	}
	isoUmountFn = func(mp string) error { unmounted = append(unmounted, mp); return nil }
	return &unmounted
}

func TestResetWorkspaceUnmountsStaleMountsBeforeDeleting(t *testing.T) {
	work := t.TempDir()
	b := &ISOBuilder{workDir: work, stage: filepath.Join(work, "iso-stage"), session: newISOSession(filepath.Join(work, "iso-session"))}
	if err := os.MkdirAll(b.session.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(work)
	stale := "40 22 7:0 / " + real + "/iso-session/iso ro - iso9660 /dev/loop0 ro\n"
	unmounted := stubMountTable(t, stale, "") // still mounted at the first look, gone at the second
	if err := b.resetWorkspace(); err != nil {
		t.Fatal(err)
	}
	if len(*unmounted) != 1 || (*unmounted)[0] != real+"/iso-session/iso" {
		t.Errorf("unmounted = %v", *unmounted)
	}
	if _, err := os.Stat(b.stage); err != nil {
		t.Errorf("the staging directory was not recreated: %v", err)
	}
}

func TestResetWorkspaceDeletesNothingWhileAMountRemains(t *testing.T) {
	work := t.TempDir()
	b := &ISOBuilder{workDir: work, stage: filepath.Join(work, "iso-stage"), session: newISOSession(filepath.Join(work, "iso-session"))}
	canary := filepath.Join(b.session.dir, "iso", "real-file")
	if err := os.MkdirAll(filepath.Dir(canary), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(canary, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(work)
	stale := "40 22 7:0 / " + real + "/iso-session/iso ro - iso9660 /dev/loop0 ro\n"
	stubMountTable(t, stale) // the unmount "succeeds" but the mount is still in the table
	isoUmountFn = func(string) error { return errors.New("target is busy") }
	err := b.resetWorkspace()
	if err == nil || !strings.Contains(err.Error(), "Nothing was deleted") {
		t.Fatalf("err = %v, want a refusal that names the mounts", err)
	}
	if _, serr := os.Stat(canary); serr != nil {
		t.Errorf("a file below a live mount was deleted: %v", serr)
	}
}

func TestResetWorkspaceWithNoMountsClearsTheOldTree(t *testing.T) {
	work := t.TempDir()
	b := &ISOBuilder{workDir: work, stage: filepath.Join(work, "iso-stage"), session: newISOSession(filepath.Join(work, "iso-session"))}
	old := filepath.Join(b.stage, "old")
	if err := os.MkdirAll(b.stage, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	stubMountTable(t, sampleMountInfo)
	if err := b.resetWorkspace(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the old staging tree survived: %v", err)
	}
}
