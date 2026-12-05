package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeDeployChain writes leaf.yml extending layers/base.yml, with an
// additionalFile at files/motd, and returns the leaf path. extra is appended to
// base.yml's systemConfig.
func writeDeployChain(t *testing.T, overlay bool, extra string) string {
	t.Helper()
	dir := t.TempDir()
	baseline := "baseline:\n  mode: overlay\n  source:\n    path: /unused.raw\n    format: raw\n"
	if !overlay {
		baseline = ""
	}
	target := "target:\n  os: ubuntu\n  dist: ubuntu24\n  arch: x86_64\n  imageType: raw\n"
	files := map[string]string{
		"layers/base.yml": "image:\n  name: base\n  version: \"1\"\n" + target + baseline +
			"systemConfig:\n  name: base\n  packages:\n    - bash\n" + extra,
		"leaf.yml": "extends: layers/base.yml\nimage:\n  name: leaf\n  version: \"1\"\n" + target +
			"systemConfig:\n  name: leaf\n  packages:\n    - sl\n",
		"files/motd": "hello\n",
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "leaf.yml")
}

// runDeployCmd runs deploy with the given args, recording the commands it runs
// and, on the first (copy) command, which files are staged. failOn makes the
// command at that index fail.
func runDeployCmd(t *testing.T, failOn int, args ...string) (cmds []string, staged map[string]string, err error) {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "ict")
	if err := os.WriteFile(exe, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	origRun, origExe := deployRun, deployExecutable
	deployExecutable = func() (string, error) { return exe, nil }
	deployRun = func(cmd string) error {
		cmds = append(cmds, cmd)
		if len(cmds) == 1 {
			staged = readStage(t, cmd)
		}
		if len(cmds)-1 == failOn {
			return errors.New("exit status 1")
		}
		return nil
	}
	t.Cleanup(func() {
		deployRun, deployExecutable = origRun, origExe
		deployHost, deployPort, deployIdentity, deployDryRun, deployClean = "", 0, "", false, false
	})
	cmd := createDeployCommand()
	cmd.SetArgs(args)
	cmd.SetOut(&strings.Builder{})
	cmd.SetErr(&strings.Builder{})
	err = cmd.Execute()
	return cmds, staged, err
}

// readStage maps each staged path (relative to the stage dir named in the
// copy command) to the file it links to, or "" for regular files.
func readStage(t *testing.T, copyCmd string) map[string]string {
	t.Helper()
	fields := strings.Fields(copyCmd)
	dir := strings.Trim(fields[4], "'")
	staged := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		target, _ := os.Readlink(path)
		staged[rel] = target
		return nil
	})
	if err != nil {
		t.Fatalf("walking stage dir: %v", err)
	}
	return staged
}

func TestDeploy_StagesChainAndRunsApply(t *testing.T) {
	leaf := writeDeployChain(t, true, "  additionalFiles:\n    - local: files/motd\n      final: /etc/motd\n")
	root := filepath.Dir(leaf)
	cmds, staged, err := runDeployCmd(t, -1, "--host", "ict@board", "--port", "2222", "-i", "/keys/id",
		"--dry-run", "--clean-cache", leaf)
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if len(cmds) != 2 {
		t.Fatalf("got %d commands, want 2: %q", len(cmds), cmds)
	}
	ssh := "ssh -p 2222 -i '/keys/id' 'ict@board'"
	wantCopy := "| " + ssh + " 'mkdir -p ict-deploy && tar -xzf - -C ict-deploy'"
	if !strings.HasPrefix(cmds[0], "tar -czhf - -C ") || !strings.HasSuffix(cmds[0], wantCopy) {
		t.Errorf("copy command = %q, want tar ... %s", cmds[0], wantCopy)
	}
	wantApply := ssh + " -t 'cd ict-deploy && sudo -E ./image-composer-tool --config image-composer-tool.yml " +
		"apply --dry-run --clean-cache templates/leaf.yml'"
	if cmds[1] != wantApply {
		t.Errorf("apply command = %q, want %q", cmds[1], wantApply)
	}
	for name, want := range map[string]string{
		"templates/leaf.yml":        leaf,
		"templates/layers/base.yml": filepath.Join(root, "layers/base.yml"),
		"templates/files/motd":      filepath.Join(root, "files/motd"),
		"image-composer-tool.yml":   "",
	} {
		if got, ok := staged[name]; !ok || got != want {
			t.Errorf("staged %s -> %q (present %v), want -> %q", name, got, ok, want)
		}
	}
	if _, ok := staged["image-composer-tool"]; !ok {
		t.Errorf("binary not staged: %v", staged)
	}
	if _, err := os.Stat(strings.Trim(strings.Fields(cmds[0])[4], "'")); !os.IsNotExist(err) {
		t.Errorf("stage dir not removed after deploy: %v", err)
	}
}

func TestDeploy_Rejects(t *testing.T) {
	tests := []struct {
		name    string
		overlay bool
		extra   string
		args    []string
		wantErr string
	}{
		{name: "missing host", overlay: true, wantErr: "--host must be"},
		{name: "host starting with a dash", overlay: true, args: []string{"--host", "-oProxyCommand=x"},
			wantErr: "--host must be"},
		{name: "host with shell characters", overlay: true, args: []string{"--host", "a;b"}, wantErr: "--host must be"},
		{name: "bad port", overlay: true, args: []string{"--host", "b", "--port", "70000"}, wantErr: "--port"},
		{name: "create-mode template", overlay: false, args: []string{"--host", "b"},
			wantErr: "requires an overlay-mode template"},
		{name: "absolute additionalFiles path", overlay: true, args: []string{"--host", "b"},
			extra:   "  additionalFiles:\n    - local: /etc/hostname\n      final: /etc/x\n",
			wantErr: "is absolute"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			leaf := writeDeployChain(t, tt.overlay, tt.extra)
			cmds, _, err := runDeployCmd(t, -1, append(tt.args, leaf)...)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			if len(cmds) != 0 {
				t.Errorf("ran %q before rejecting the input", cmds)
			}
		})
	}
}

func TestDeploy_ReportsFailures(t *testing.T) {
	tests := []struct {
		name     string
		failOn   int
		wantCmds int
		wantErr  string
	}{
		{name: "copy fails", failOn: 0, wantCmds: 1, wantErr: "copying files to b"},
		{name: "remote apply fails", failOn: 1, wantCmds: 2, wantErr: "apply on b failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			leaf := writeDeployChain(t, true, "")
			cmds, _, err := runDeployCmd(t, tt.failOn, "--host", "b", leaf)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			if len(cmds) != tt.wantCmds {
				t.Errorf("ran %d commands, want %d", len(cmds), tt.wantCmds)
			}
		})
	}
}

func TestCommonDir(t *testing.T) {
	tests := []struct {
		paths []string
		want  string
	}{
		{[]string{"/a/b/leaf.yml"}, "/a/b"},
		{[]string{"/a/b/leaf.yml", "/a/b/layers/c.yml"}, "/a/b"},
		{[]string{"/a/b/leaf.yml", "/a/files/x"}, "/a"},
		{[]string{"/a/bc/leaf.yml", "/a/b/x"}, "/a"},
		{[]string{"/a/leaf.yml", "/b/x"}, "/"},
	}
	for _, tt := range tests {
		if got := commonDir(tt.paths); got != tt.want {
			t.Errorf("commonDir(%q) = %q, want %q", tt.paths, got, tt.want)
		}
	}
}

func TestDeployIdentityPath(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	tests := []struct{ in, want string }{
		{"~/.ssh/id", "/home/u/.ssh/id"},
		{"~", "/home/u"},
		{"/keys/./id", "/keys/id"},
		{"keys/id", "keys/id"},
		{"~other/id", "~other/id"},
	}
	for _, tt := range tests {
		if got := deployIdentityPath(tt.in); got != tt.want {
			t.Errorf("deployIdentityPath(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
