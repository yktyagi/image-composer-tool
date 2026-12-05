package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
)

// writeDeployChain writes leaf.yml extending layers/base.yml, with an
// additionalFile at files/motd, and returns the leaf path. extra is appended to
// base.yml's systemConfig.
func writeDeployChain(t *testing.T, overlay bool, extra string) string {
	t.Helper()
	// The fixture targets x86_64, which the staged binary must match.
	origArch := deployHostArch
	deployHostArch = "amd64"
	t.Cleanup(func() { deployHostArch = origArch })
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
	origRun, origExe, origArch := deployRun, deployExecutable, deployHostArch
	deployExecutable = func() (string, error) { return exe, nil }
	deployHostArch = "amd64"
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
		deployRun, deployExecutable, deployHostArch = origRun, origExe, origArch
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
	if len(cmds) != 3 {
		t.Fatalf("got %d commands, want 3: %q", len(cmds), cmds)
	}
	ssh := "ssh -o RemoteCommand=none -p 2222 -i '/keys/id' 'ict@board'"
	wantCopy := "| " + ssh + " -T 'cd && mkdir -p -m 700 ict-deploy && chmod 700 ict-deploy && " +
		"{ find ict-deploy/.incoming -type d -exec chmod u+w {} + 2>/dev/null; rm -rf ict-deploy/.incoming; } && " +
		"mkdir -m 700 ict-deploy/.incoming && tar -xzpf - -C ict-deploy/.incoming && " +
		"find ict-deploy/.incoming -type d -exec chmod u+w {} +'"
	if !strings.HasPrefix(cmds[0], "tar -czhf - -C ") || !strings.HasSuffix(cmds[0], wantCopy) {
		t.Errorf("copy command = %q, want tar ... %s", cmds[0], wantCopy)
	}
	wantInstall := ssh + " -T 'cd && { find ict-deploy/templates ict-deploy/config -type d -exec chmod u+w {} + " +
		"2>/dev/null; rm -rf ict-deploy/templates ict-deploy/config; } && " +
		"mv -f ict-deploy/.incoming/* ict-deploy/ && rmdir ict-deploy/.incoming'"
	if cmds[1] != wantInstall {
		t.Errorf("install command = %q, want %q", cmds[1], wantInstall)
	}
	wantApply := ssh + " -t 'cd && cd ./ict-deploy && sudo -E ./image-composer-tool --config image-composer-tool.yml " +
		"apply --dry-run --clean-cache templates/leaf.yml'"
	if cmds[2] != wantApply {
		t.Errorf("apply command = %q, want %q", cmds[2], wantApply)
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
		{name: "install of the copied files fails", failOn: 1, wantCmds: 2, wantErr: "installing the copied files on b"},
		{name: "remote apply fails", failOn: 2, wantCmds: 3, wantErr: "apply on b failed"},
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

func TestDeploy_CancelledBeforeApplyDoesNotRunApply(t *testing.T) {
	leaf := writeDeployChain(t, true, "")
	exe := filepath.Join(t.TempDir(), "ict")
	if err := os.WriteFile(exe, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var cmds []string
	origRun, origExe := deployRun, deployExecutable
	deployExecutable = func() (string, error) { return exe, nil }
	deployRun = func(c string) error {
		cmds = append(cmds, c)
		cancel() // a signal arrives while the files are being copied
		return nil
	}
	t.Cleanup(func() {
		deployRun, deployExecutable = origRun, origExe
		deployHost, deployPort, deployIdentity, deployDryRun, deployClean = "", 0, "", false, false
	})
	cmd := createDeployCommand()
	cmd.SetArgs([]string{"--host", "ict@board", leaf})
	cmd.SetOut(&strings.Builder{})
	cmd.SetErr(&strings.Builder{})
	err := cmd.ExecuteContext(ctx)
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("deploy err = %v, want it to wrap context.Canceled", err)
	}
	if len(cmds) != 1 {
		t.Fatalf("ran %d remote commands after cancellation, want only the copy: %v", len(cmds), cmds)
	}
}

func TestDeploy_RejectsAbsoluteExtends(t *testing.T) {
	leaf := writeDeployChain(t, true, "")
	data, err := os.ReadFile(leaf)
	if err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(filepath.Dir(leaf), "layers", "base.yml")
	data = []byte(strings.Replace(string(data), "extends: layers/base.yml", "extends: "+abs, 1))
	if err := os.WriteFile(leaf, data, 0o644); err != nil {
		t.Fatal(err)
	}
	cmds, _, err := runDeployCmd(t, -1, "--host", "b", leaf)
	if err == nil || !strings.Contains(err.Error(), "by absolute path") {
		t.Fatalf("err = %v, want an absolute extends rejection", err)
	}
	if len(cmds) != 0 {
		t.Errorf("ran %q before rejecting the input", cmds)
	}
}

func TestDeploy_StagesSSHKeyFiles(t *testing.T) {
	extra := "  users:\n    - name: admin\n      sshAuthorizedKeysFiles:\n        - keys/admin.pub\n"
	leaf := writeDeployChain(t, true, extra)
	key := filepath.Join(filepath.Dir(leaf), "keys", "admin.pub")
	if err := os.MkdirAll(filepath.Dir(key), 0o755); err != nil {
		t.Fatal(err)
	}
	pub := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl admin@host\n"
	if err := os.WriteFile(key, []byte(pub), 0o644); err != nil {
		t.Fatal(err)
	}
	_, staged, err := runDeployCmd(t, -1, "--host", "b", "--dry-run", leaf)
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if got := staged["templates/keys/admin.pub"]; got != key {
		t.Errorf("staged templates/keys/admin.pub -> %q, want -> %q (staged: %v)", got, key, staged)
	}
}

func TestDeploy_RemovesStageDirWhenStagingFails(t *testing.T) {
	leaf := writeDeployChain(t, true, "")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	origExe := deployExecutable
	deployExecutable = func() (string, error) { return "", errors.New("no binary") }
	t.Cleanup(func() {
		deployExecutable = origExe
		deployHost, deployPort, deployIdentity, deployDryRun, deployClean = "", 0, "", false, false
	})
	cmd := createDeployCommand()
	cmd.SetArgs([]string{"--host", "b", leaf})
	cmd.SetOut(&strings.Builder{})
	cmd.SetErr(&strings.Builder{})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "no binary") {
		t.Fatalf("err = %v, want the staging failure", err)
	}
	if entries, err := os.ReadDir(tmp); err != nil || len(entries) != 0 {
		t.Errorf("staging directory left behind: %v (err %v)", entries, err)
	}
}

func TestDeploy_CancelledDuringApplyIsACancellation(t *testing.T) {
	leaf := writeDeployChain(t, true, "")
	exe := filepath.Join(t.TempDir(), "ict")
	if err := os.WriteFile(exe, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	origRun, origExe := deployRun, deployExecutable
	deployExecutable = func() (string, error) { return exe, nil }
	deployRun = func(string) error {
		calls++
		if calls == 3 {
			cancel() // Ctrl-C ends the remote apply, and ssh exits with its status
			return errors.New("command failed: exit status 130")
		}
		return nil
	}
	t.Cleanup(func() {
		deployRun, deployExecutable = origRun, origExe
		deployHost, deployPort, deployIdentity, deployDryRun, deployClean = "", 0, "", false, false
	})
	cmd := createDeployCommand()
	cmd.SetArgs([]string{"--host", "b", leaf})
	cmd.SetOut(&strings.Builder{})
	cmd.SetErr(&strings.Builder{})
	if err := cmd.ExecuteContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want it to wrap context.Canceled", err)
	}
}

const deployTestPubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl admin@host\n"

func TestDeploy_RejectsInputsApplyWouldReject(t *testing.T) {
	keyUsers := "  users:\n    - name: admin\n      sshAuthorizedKeysFiles:\n        - %s\n"
	tests := []struct {
		name    string
		extra   func(t *testing.T, dir string) string
		wantErr string
	}{
		{name: "symlinked key file", wantErr: "admin.pub", extra: func(t *testing.T, dir string) string {
			real := filepath.Join(dir, "real.pub")
			if err := os.WriteFile(real, []byte(deployTestPubKey), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(dir, "keys"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, filepath.Join(dir, "keys", "admin.pub")); err != nil {
				t.Fatal(err)
			}
			return strings.Replace(keyUsers, "%s", "keys/admin.pub", 1)
		}},
		{name: "malformed key file", wantErr: "admin.pub", extra: func(t *testing.T, dir string) string {
			if err := os.MkdirAll(filepath.Join(dir, "keys"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "keys", "admin.pub"), []byte("not a key\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return strings.Replace(keyUsers, "%s", "keys/admin.pub", 1)
		}},
		{name: "absolute key file", wantErr: "by absolute path", extra: func(t *testing.T, dir string) string {
			abs := filepath.Join(dir, "abs.pub")
			if err := os.WriteFile(abs, []byte(deployTestPubKey), 0o644); err != nil {
				t.Fatal(err)
			}
			return strings.Replace(keyUsers, "%s", abs, 1)
		}},
		{name: "additionalFiles source that is a directory", wantErr: "must be a regular file",
			extra: func(t *testing.T, dir string) string {
				return "  additionalFiles:\n    - local: files\n      final: /etc/x\n"
			}},
		{name: "local repository package", wantErr: "uses local files", extra: func(t *testing.T, dir string) string {
			return "packageRepositories:\n  - codename: vendor\n    pkey: \"[trusted=yes]\"\n" +
				"    packages:\n      - ./vendor.deb\n"
		}},
		{name: "local repository path", wantErr: "uses local files", extra: func(t *testing.T, dir string) string {
			return "packageRepositories:\n  - codename: vendor\n    pkey: \"[trusted=yes]\"\n    path: /var/vendor\n"
		}},
		{name: "local repository key", wantErr: "uses local files", extra: func(t *testing.T, dir string) string {
			return "packageRepositories:\n  - codename: vendor\n    pkey: /keys/vendor.gpg\n" +
				"    url: https://example.com/repo\n"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			leaf := writeDeployChain(t, true, "")
			dir := filepath.Dir(leaf)
			extra := tt.extra(t, dir)
			base := filepath.Join(dir, "layers", "base.yml")
			data, err := os.ReadFile(base)
			if err != nil {
				t.Fatal(err)
			}
			text := string(data) + extra
			if err := os.WriteFile(base, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			cmds, _, err := runDeployCmd(t, -1, "--host", "b", leaf)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			if len(cmds) != 0 {
				t.Errorf("ran %q before rejecting the input", cmds)
			}
		})
	}
}

func TestDeploy_RejectsTargetsTheBundleCannotRun(t *testing.T) {
	tests := []struct {
		name     string
		from, to string
		wantErr  string
	}{
		{name: "provider without overlay support", from: "os: ubuntu\n  dist: ubuntu24",
			to: "os: azure-linux\n  dist: azl3", wantErr: "has no overlay support"},
		{name: "binary built for another architecture", from: "arch: x86_64", to: "arch: aarch64",
			wantErr: "cannot run it"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			leaf := writeDeployChain(t, true, "")
			dir := filepath.Dir(leaf)
			for _, name := range []string{"leaf.yml", "layers/base.yml"} {
				path := filepath.Join(dir, name)
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(strings.ReplaceAll(string(data), tt.from, tt.to)), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cmds, _, err := runDeployCmd(t, -1, "--host", "b", leaf)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			if len(cmds) != 0 {
				t.Errorf("ran %q before rejecting the input", cmds)
			}
		})
	}
}

func TestDeploy_StagesTheDirectoriesReferencesClimbThrough(t *testing.T) {
	dir := t.TempDir()
	leaf := filepath.Join(dir, "bkc", "project", "leaf.yml")
	content := "image:\n  name: leaf\n  version: \"1\"\n" +
		"target:\n  os: ubuntu\n  dist: ubuntu24\n  arch: x86_64\n  imageType: raw\n" +
		"baseline:\n  mode: overlay\n  source:\n    path: /unused.raw\n    format: raw\n" +
		"systemConfig:\n  name: leaf\n  packages:\n    - sl\n" +
		"  additionalFiles:\n    - local: ../../bkc/files/motd\n      final: /etc/motd\n"
	motd := filepath.Join(dir, "bkc", "files", "motd")
	for path, data := range map[string]string{leaf: content, motd: "hello\n"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmds, staged, err := runDeployCmd(t, -1, "--host", "b", "--dry-run", leaf)
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	// From templates/bkc/project, ../../bkc/files/motd names the staged copy.
	if got := staged["templates/bkc/files/motd"]; got != motd {
		t.Errorf("staged templates/bkc/files/motd -> %q, want -> %q (staged: %v)", got, motd, staged)
	}
	if want := "templates/bkc/project/leaf.yml"; !strings.Contains(cmds[len(cmds)-1], want) {
		t.Errorf("apply command %q does not name %s", cmds[len(cmds)-1], want)
	}
}

func TestDeploy_StagesTheDirectoryAReferenceWasFoundUnder(t *testing.T) {
	dir := t.TempDir()
	// Resolution finds ../../a/files/motd under /dir/a/b, an ancestor of the
	// template's directory, by climbing to /dir. The staging root must reach /dir,
	// not stop at the common directory of the files (/dir/a).
	leaf := filepath.Join(dir, "a", "b", "c", "leaf.yml")
	content := "image:\n  name: leaf\n  version: \"1\"\n" +
		"target:\n  os: ubuntu\n  dist: ubuntu24\n  arch: x86_64\n  imageType: raw\n" +
		"baseline:\n  mode: overlay\n  source:\n    path: /unused.raw\n    format: raw\n" +
		"systemConfig:\n  name: leaf\n  packages:\n    - sl\n" +
		"  additionalFiles:\n    - local: ../../a/files/motd\n      final: /etc/motd\n"
	motd := filepath.Join(dir, "a", "files", "motd")
	for path, data := range map[string]string{leaf: content, motd: "hello\n"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, staged, err := runDeployCmd(t, -1, "--host", "b", "--dry-run", leaf)
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	// From templates/a/b, ../../a/files/motd names the staged templates/a/files/motd.
	if got := staged["templates/a/files/motd"]; got != motd {
		t.Errorf("staged templates/a/files/motd -> %q, want -> %q (staged: %v)", got, motd, staged)
	}
}

func TestDeploy_ResolvesSSHKeysAgainstTheirOwnLayer(t *testing.T) {
	dir := t.TempDir()
	head := "image:\n  name: %s\n  version: \"1\"\n" +
		"target:\n  os: ubuntu\n  dist: ubuntu24\n  arch: x86_64\n  imageType: raw\n"
	baseline := "baseline:\n  mode: overlay\n  source:\n    path: /unused.raw\n    format: raw\n"
	base := filepath.Join(dir, "bkc", "project", "sub", "deep", "base.yml")
	leaf := filepath.Join(dir, "bkc", "project", "leaf.yml")
	key := filepath.Join(dir, "bkc", "keys", "admin.pub")
	// The same reference also matches a file under the base layer's directory,
	// which the leaf's own lookup never reaches.
	decoy := filepath.Join(dir, "bkc", "project", "bkc", "keys", "admin.pub")
	files := map[string]string{
		base: fmt.Sprintf(head, "base") + baseline + "systemConfig:\n  name: base\n  packages:\n    - bash\n",
		leaf: "extends: sub/deep/base.yml\n" + fmt.Sprintf(head, "leaf") +
			"systemConfig:\n  name: leaf\n  packages:\n    - sl\n  users:\n    - name: admin\n" +
			"      sshAuthorizedKeysFiles:\n        - ../../bkc/keys/admin.pub\n",
		key:   deployTestPubKey,
		decoy: deployTestPubKey,
	}
	for path, data := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, staged, err := runDeployCmd(t, -1, "--host", "b", "--dry-run", leaf)
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	// From templates/bkc/project, ../../bkc/keys/admin.pub names the staged copy.
	if got := staged["templates/bkc/keys/admin.pub"]; got != key {
		t.Errorf("staged templates/bkc/keys/admin.pub -> %q, want -> %q (staged: %v)", got, key, staged)
	}
}

func TestReferenceAncestors_RejectsClimbingAboveTheRoot(t *testing.T) {
	dir := t.TempDir()
	leaf := filepath.Join(dir, "leaf.yml")
	ref := strings.Repeat("../", strings.Count(dir, "/")+2) + "etc/hostname"
	content := "extends: " + ref + "\n"
	if err := os.WriteFile(leaf, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := referenceAncestors([]string{leaf}); err == nil || !strings.Contains(err.Error(), "climbs above the root") {
		t.Fatalf("err = %v, want a rejection of a reference that climbs above the root", err)
	}
}

func TestWithCancellation_RemoteInterruptStatus(t *testing.T) {
	interrupted := exec.Command("sh", "-c", "exit 130").Run()
	failed := exec.Command("sh", "-c", "exit 1").Run()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "remote apply interrupted", err: fmt.Errorf("apply failed: %w", interrupted), want: true},
		{name: "ordinary failure", err: fmt.Errorf("apply failed: %w", failed), want: false},
		{name: "not an exit status", err: errors.New("exit status 130"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := withCancellation(context.Background(), tt.err)
			if errors.Is(got, context.Canceled) != tt.want {
				t.Errorf("withCancellation(%v) cancelled = %v, want %v", tt.err, !tt.want, tt.want)
			}
		})
	}
}

func TestDeployHostPattern(t *testing.T) {
	tests := []struct {
		host string
		want bool
	}{
		{"board", true}, {"ict@board.example.com", true}, {"_admin@board", true}, {"::1", true},
		{"user@2001:db8::1", true}, {"-oProxyCommand=x", false}, {"a;b", false}, {"a b", false}, {"", false},
	}
	for _, tt := range tests {
		if got := deployHostPattern.MatchString(tt.host); got != tt.want {
			t.Errorf("deployHostPattern.MatchString(%q) = %v, want %v", tt.host, got, tt.want)
		}
	}
}

// The log file keeps its name but moves into a subdirectory, so it cannot be the
// binary or the generated config at the top of the deploy directory.
func TestWriteDeployGlobalConfig_LogFileInSubdirectory(t *testing.T) {
	prev := *config.Global()
	t.Cleanup(func() { config.SetGlobal(&prev) })
	for _, logFile := range []string{"/var/log/image-composer-tool", "image-composer-tool.yml"} {
		gc := config.DefaultGlobalConfig()
		gc.Logging.File = logFile
		config.SetGlobal(gc)
		path := filepath.Join(t.TempDir(), "image-composer-tool.yml")
		if err := writeDeployGlobalConfig(path); err != nil {
			t.Fatalf("writeDeployGlobalConfig: %v", err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "./logs/" + filepath.Base(logFile)
		if !strings.Contains(string(data), want) {
			t.Errorf("deploy config for log file %q does not contain %q:\n%s", logFile, want, data)
		}
	}
}

func TestIsLocalRepositoryKey(t *testing.T) {
	tests := []struct {
		key  string
		want bool
	}{
		{"https://example.com/key.gpg", false}, {"http://example.com/key.gpg", false}, {"[trusted=yes]", false},
		{"", false}, {"/keys/vendor.gpg", true}, {"file:///keys/vendor.gpg", true}, {"./keys/vendor.gpg", true},
		{"keys/vendor.gpg", true},
	}
	for _, tt := range tests {
		if got := isLocalRepositoryKey(tt.key); got != tt.want {
			t.Errorf("isLocalRepositoryKey(%q) = %v, want %v", tt.key, got, tt.want)
		}
	}
}
