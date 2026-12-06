package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/open-edge-platform/image-composer-tool/internal/chroot/deb"
	"github.com/open-edge-platform/image-composer-tool/internal/config"
	"github.com/open-edge-platform/image-composer-tool/internal/provider/debian13"
	"github.com/open-edge-platform/image-composer-tool/internal/provider/ubuntu"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/logger"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/shell"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// deployRemoteDir is where deploy unpacks on the target, relative to the SSH
// user's home directory; every remote command starts with a bare cd so it does not
// depend on where the login shell starts. Re-deploys reuse it, so the package cache
// persists.
const deployRemoteDir = "ict-deploy"

var (
	deployHost     string // --host: [USER@]HOST of the target
	deployPort     int    // --port: SSH port (0 = ssh default)
	deployIdentity string // --identity: SSH private key file
	deployDryRun   bool   // --dry-run: passed to the remote apply
	deployClean    bool   // --clean-cache: passed to the remote apply

	// deployRun and deployExecutable are seams so tests can run without SSH.
	deployRun        = shell.ExecCmdInteractive
	deployExecutable = os.Executable

	// deployHostArch is the architecture of the binary deploy copies to the target.
	deployHostArch = runtime.GOARCH

	// The host and the template path are put on the remote command line, so
	// they are restricted to characters that need no shell quoting.
	deployHostPattern = regexp.MustCompile(`^[A-Za-z0-9_:][A-Za-z0-9._@:%-]*$`)
	deployPathPattern = regexp.MustCompile(`^[A-Za-z0-9._/+-]+$`)
)

// createDeployCommand creates the deploy subcommand.
func createDeployCommand() *cobra.Command {
	deployCmd := &cobra.Command{
		Use:   "deploy --host [USER@]HOST [flags] TEMPLATE_FILE",
		Short: "Copy this tool to a remote system and apply an overlay template there over SSH",
		Long: `Apply an overlay-mode image template to a remote machine over SSH.

deploy copies this image-composer-tool binary, its configuration, the template,
the templates it extends and its relative additionalFiles to ~/` + deployRemoteDir + `
on the target, then, from that directory, runs
"sudo -E ./image-composer-tool --config image-composer-tool.yml apply templates/<template>"
and streams the output. SSH and sudo on the target may prompt for passwords. The target needs
SSH access, sudo and tar, and a Debian or Ubuntu target needs dpkg-dev when the template has a
packageRepositories entry with packages, because apply builds a repository from them with
dpkg-scanpackages. See "apply" for what is changed on the target;
--dry-run does not modify the target, apart from downloading packages into its cache.`,
		Args:              cobra.ExactArgs(1),
		RunE:              executeDeploy,
		SilenceUsage:      true,
		ValidArgsFunction: templateFileCompletion,
	}
	deployCmd.Flags().StringVar(&deployHost, "host", "", "Target to deploy to, as [USER@]HOST (required)")
	deployCmd.Flags().IntVar(&deployPort, "port", 0, "SSH port on the target (default: the ssh default)")
	deployCmd.Flags().StringVarP(&deployIdentity, "identity", "i", "", "SSH private key file")
	deployCmd.Flags().BoolVar(&deployDryRun, "dry-run", false,
		"Run apply --dry-run on the target: show the plan without modifying it")
	deployCmd.Flags().BoolVar(&deployClean, "clean-cache", false,
		"Run apply --clean-cache on the target: delete its downloaded packages first")
	return deployCmd
}

// executeDeploy stages the files apply needs, copies them to the target and
// runs apply there.
func executeDeploy(cmd *cobra.Command, args []string) (err error) {
	if !deployHostPattern.MatchString(deployHost) {
		return fmt.Errorf("--host must be [USER@]HOST, got %q", deployHost)
	}
	if deployPort < 0 || deployPort > 65535 {
		return fmt.Errorf("--port must be between 0 and 65535 (0 uses the ssh default), got %d", deployPort)
	}
	stageDir, leaf, err := stageDeployBundle(args[0])
	if err != nil {
		return err
	}
	defer func() {
		if rmErr := os.RemoveAll(stageDir); rmErr != nil {
			logger.Logger().Warnf("Failed to remove deploy staging directory %s: %v", stageDir, rmErr)
		}
	}()

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	defer shell.SetContext(ctx)()

	sshCmd := deploySSHCommand()
	// The directory holds the template and config, so keep it private to the SSH
	// user even if it already existed with looser permissions.
	// The bundle is unpacked into a scratch directory first. The templates and
	// config directories are replaced in a second command that runs only once the
	// whole transfer pipeline has succeeded, so a transfer that fails part way, even
	// one that leaves a valid but incomplete archive, keeps the last working bundle.
	// Replacing them removes a file that was removed or moved locally; the package
	// cache and workspace are kept.
	// tar -p keeps the archived modes instead of applying the SSH user's umask: apply
	// preserves a copied file's mode (cp -p), so a 0644 additional file must not
	// arrive as 0600. The 0700 deploy directory keeps the files private.
	unpack := fmt.Sprintf("cd && mkdir -p -m 700 %[1]s && chmod 700 %[1]s && "+
		"{ find %[1]s/.incoming -type d -exec chmod u+w {} + 2>/dev/null; rm -rf %[1]s/.incoming; } && "+
		"mkdir -m 700 %[1]s/.incoming && tar -xzpf - -C %[1]s/.incoming && "+
		"find %[1]s/.incoming -type d -exec chmod u+w {} +", deployRemoteDir)
	// Directories are made owner-writable after unpacking, for what an earlier deploy
	// left behind (including a scratch directory from a transfer that failed part way)
	// and in the install step, because tar -p keeps a read-only directory mode (a
	// read-only config directory, say) and a directory cannot be moved or removed
	// otherwise. File modes are not touched.
	install := fmt.Sprintf("cd && { find %[1]s/templates %[1]s/config -type d -exec chmod u+w {} + 2>/dev/null; "+
		"rm -rf %[1]s/templates %[1]s/config; } && "+
		"mv -f %[1]s/.incoming/* %[1]s/ && rmdir %[1]s/.incoming", deployRemoteDir)
	// -T keeps ssh from allocating a terminal, which a RequestTTY setting in the
	// user's ssh config would otherwise force and which would corrupt the archive.
	copyCmd := fmt.Sprintf("tar -czhf - -C %s . | %s -T %s", shell.QuoteArg(stageDir), sshCmd, shell.QuoteArg(unpack))
	logger.Logger().Infof("Copying image-composer-tool and %s to %s:%s", leaf, deployHost, deployRemoteDir)
	if err := deployRun(copyCmd); err != nil {
		return withCancellation(ctx, fmt.Errorf("copying files to %s: %w", deployHost, err))
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("deploy cancelled before installing the copied files on %s: %w", deployHost, err)
	}
	if err := deployRun(sshCmd + " -T " + shell.QuoteArg(install)); err != nil {
		return withCancellation(ctx, fmt.Errorf("installing the copied files on %s: %w", deployHost, err))
	}
	// ./ keeps a CDPATH set on the target from choosing another ict-deploy directory.
	apply := "cd && cd ./" + deployRemoteDir + " && sudo -E ./image-composer-tool --config image-composer-tool.yml apply "
	if deployDryRun {
		apply += "--dry-run "
	}
	if deployClean {
		apply += "--clean-cache "
	}
	// -t gives sudo a terminal to prompt on and forwards Ctrl-C to the remote apply.
	if err := deployRun(sshCmd + " -t " + shell.QuoteArg(apply+leaf)); err != nil {
		return withCancellation(ctx, fmt.Errorf("apply on %s failed: %w", deployHost, err))
	}
	return nil
}

// withCancellation marks err as a cancellation when ctx was cancelled or the
// command exited with the interrupt status, so a Ctrl-C or SIGTERM that ends the
// ssh command (the remote apply exits 130) leaves deploy with the cancellation
// exit status, not an ordinary failure.
func withCancellation(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("%w: %w", err, ctxErr)
	}
	// ssh -t puts the local terminal in raw mode, so Ctrl-C reaches the remote
	// apply as input and this process is never signalled: the cancellation
	// shows only as the remote exit status.
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == signalExitCode {
		return fmt.Errorf("%w: %w", err, context.Canceled)
	}
	return err
}

// deploySSHCommand returns the ssh invocation for the target, without a
// remote command.
func deploySSHCommand() string {
	// RemoteCommand=none: every invocation passes its own remote command, which
	// OpenSSH refuses to combine with a RemoteCommand from an alias in the user's
	// ssh config.
	parts := []string{"ssh", "-o", "RemoteCommand=none"}
	if deployPort != 0 {
		parts = append(parts, "-p", strconv.Itoa(deployPort))
	}
	if deployIdentity != "" {
		parts = append(parts, "-i", shell.QuoteArg(deployIdentityPath(deployIdentity)))
	}
	return strings.Join(append(parts, shell.QuoteArg(deployHost)), " ")
}

// deployIdentityPath expands a leading ~ in the identity path, which the shell
// would not expand once the path is quoted, and cleans the result.
func deployIdentityPath(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, path[1:])
		}
	}
	return filepath.Clean(path)
}

// stageDeployBundle builds the directory deploy copies to the target: the
// binary, the config dir, a global config with relative paths, and the
// template files under templates/ with their relative layout kept, so extends
// and additionalFiles resolve on the target as they do here. It returns the
// directory and the leaf template's path inside it.
func stageDeployBundle(templatePath string) (stageDir, leaf string, err error) {
	merged, chainPaths, err := config.ResolveAndMergeExtendsChain(templatePath, nil)
	if err != nil {
		return "", "", fmt.Errorf("loading template: %w", err)
	}
	if err := checkApplyTemplate(merged); err != nil {
		return "", "", fmt.Errorf("deploy runs apply on the target, which cannot use this template: %w", err)
	}
	if err := checkDeployTarget(merged.Target); err != nil {
		return "", "", err
	}
	if err := rejectAbsoluteReferences(chainPaths); err != nil {
		return "", "", err
	}
	if err := rejectLocalRepositoryFiles(merged); err != nil {
		return "", "", err
	}
	// Load the template as apply will, so what apply rejects (a symlinked or
	// malformed SSH key file, for example) fails here, before anything is
	// transferred or replaced on the target.
	if _, err := config.LoadAndMergeTemplate(templatePath); err != nil {
		return "", "", fmt.Errorf("loading template: %w", err)
	}
	extraFiles, err := deployAdditionalFiles(merged, chainPaths)
	if err != nil {
		return "", "", err
	}
	extraFiles = append(extraFiles, deploySSHKeyFiles(merged)...)
	ancestors, err := referenceAncestors(chainPaths)
	if err != nil {
		return "", "", err
	}
	root := commonDir(append(append(append([]string{}, chainPaths...), extraFiles...), ancestors...))
	leaf, err = filepath.Rel(root, chainPaths[len(chainPaths)-1])
	if err != nil {
		return "", "", fmt.Errorf("locating template: %w", err)
	}
	leaf = filepath.ToSlash(filepath.Join("templates", leaf))
	if !deployPathPattern.MatchString(leaf) {
		return "", "", fmt.Errorf("template path %q has characters deploy cannot pass to the target; rename it", leaf)
	}

	// dir, not the named result, is removed on failure: a failing return sets
	// stageDir to "" before this defer runs.
	dir, err := os.MkdirTemp("", "ict-deploy-")
	if err != nil {
		return "", "", fmt.Errorf("creating deploy staging directory: %w", err)
	}
	defer func() {
		if err != nil {
			if rmErr := os.RemoveAll(dir); rmErr != nil {
				logger.Logger().Warnf("Failed to remove deploy staging directory %s: %v", dir, rmErr)
			}
		}
	}()
	if err := stageDeployFiles(dir, root, append(chainPaths, extraFiles...)); err != nil {
		return "", "", err
	}
	return dir, leaf, nil
}

// rejectAbsoluteReferences fails when a template in the chain names its parent
// or an SSH key file by absolute path. The YAML is
// copied unchanged, so the target would look for that path on its own disk
// instead of in the staged bundle. The files are read from the YAML as written:
// loading resolves relative paths to absolute ones, which would hide the
// difference.
func rejectAbsoluteReferences(chainPaths []string) error {
	for _, p := range chainPaths {
		raw, err := readRawTemplate(p)
		if err != nil {
			return err
		}
		refs := append([]string{strings.TrimSpace(raw.Extends)}, deploySSHKeyRefs(raw)...)
		for _, ref := range refs {
			if filepath.IsAbs(ref) {
				return fmt.Errorf("template %s names %q by absolute path; deploy only copies files referenced "+
					"relative to the template", p, ref)
			}
		}
	}
	return nil
}

// readRawTemplate parses a template file as written, without resolving its
// relative paths.
func readRawTemplate(path string) (*config.ImageTemplate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading template %s: %w", path, err)
	}
	var raw config.ImageTemplate
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parsing template %s: %w", path, err)
	}
	return &raw, nil
}

// referenceAncestors returns a path inside each directory the staging root must
// contain for the unchanged relative references to resolve on the target. For
// every reference that is the directory it was resolved under (the resolver also
// searches the ancestors of each template's directory) and the directory its
// leading ".." components climb to: a reference such as ../../bkc/files/motd
// climbs out of the staged tree and back in through a directory name only if
// that name is staged too. A reference that climbs above the filesystem root is
// rejected, since the target would resolve it from a different place.
func referenceAncestors(chainPaths []string) ([]string, error) {
	var ancestors []string
	add := func(base, ref string) error {
		top := base
		for _, part := range strings.Split(filepath.ToSlash(filepath.Clean(ref)), "/") {
			if part != ".." {
				break
			}
			up := filepath.Dir(top)
			if up == top {
				return fmt.Errorf("%q climbs above the root of the file system from %s", ref, base)
			}
			top = up
		}
		ancestors = append(ancestors, filepath.Join(base, "ancestor"), filepath.Join(top, "ancestor"))
		return nil
	}
	for _, p := range chainPaths {
		raw, err := readRawTemplate(p)
		if err != nil {
			return nil, err
		}
		if ref := strings.TrimSpace(raw.Extends); ref != "" && !filepath.IsAbs(ref) {
			if err := add(filepath.Dir(p), ref); err != nil {
				return nil, fmt.Errorf("template %s: extends %w", p, err)
			}
		}
		// An SSH key path is resolved against the template that declares it alone, as
		// loading does; an additionalFiles path against the whole chain, as apply does.
		keys := deploySSHKeyRefs(raw)
		var files []string
		for _, f := range raw.SystemConfig.AdditionalFiles {
			files = append(files, f.Local)
		}
		for _, group := range []struct {
			refs  []string
			paths []string
		}{{keys, []string{p}}, {files, chainPaths}} {
			for _, ref := range group.refs {
				if ref == "" || filepath.IsAbs(ref) {
					continue
				}
				if _, base, found := config.ResolveTemplateRelativeBase(group.paths, ref); found {
					if err := add(base, ref); err != nil {
						return nil, fmt.Errorf("template %s: %w", p, err)
					}
				}
			}
		}
	}
	return ancestors, nil
}

// checkDeployTarget fails when the target cannot run apply from the bundle:
// the provider has no overlay support, or the binary deploy copies, the one
// running here, was built for another architecture than the template's target.
// Both are known locally, before anything on the target is replaced.
func checkDeployTarget(target config.TargetInfo) error {
	if !deployOverlaySupported(target) {
		return fmt.Errorf("apply is not supported for target %s/%s/%s: the provider has no overlay support",
			target.OS, target.Dist, target.Arch)
	}
	want, err := deb.NormalizeDebArch(target.Arch)
	if err != nil {
		return fmt.Errorf("target architecture: %w", err)
	}
	have, err := deb.NormalizeDebArch(deployHostArch)
	if err != nil {
		return fmt.Errorf("this binary's architecture: %w", err)
	}
	if want != have {
		return fmt.Errorf("deploy copies this %s binary to the target, which cannot run it for the %s target "+
			"architecture %q; run deploy from a %s build", have, want, target.Arch, want)
	}
	return nil
}

// deployOverlaySupported reports whether the target's provider supports overlay
// templates, as apply checks on the target. The providers are not registered
// here: that sets up chroot directories on the machine deploy runs from.
func deployOverlaySupported(target config.TargetInfo) bool {
	switch target.OS {
	case ubuntu.OsName:
		return ubuntu.SupportsOverlay(target.Dist, target.Arch)
	case debian13.OsName:
		return debian13.SupportsOverlay(target.Dist, target.Arch)
	default:
		return false
	}
}

// rejectLocalRepositoryFiles fails when a package repository reads files from
// the local disk: a local path, local entries in packages, or a local GPG key (any key that is not an http(s) URL or [trusted=yes]).
// Deploy does not copy them, and the target would look for them on its own disk.
// https:// package entries and key URLs are fetched on the target.
func rejectLocalRepositoryFiles(t *config.ImageTemplate) error {
	for _, repo := range t.PackageRepositories {
		var local []string
		if repo.Path != "" {
			local = append(local, repo.Path)
		}
		for _, entry := range repo.Packages {
			if !strings.HasPrefix(entry, "https://") {
				local = append(local, entry)
			}
		}
		for _, key := range append([]string{repo.PKey}, repo.PKeys...) {
			if isLocalRepositoryKey(key) {
				local = append(local, key)
			}
		}
		if len(local) > 0 {
			return fmt.Errorf("packageRepositories %q uses local files %q; deploy does not copy them, so use "+
				"https:// URLs or run apply on the target", repo.Codename, local)
		}
	}
	return nil
}

// isLocalRepositoryKey reports whether a repository key names a file: the
// resolver treats every key that is not an http(s) URL or [trusted=yes] as a
// local file name, relative ones included.
func isLocalRepositoryKey(key string) bool {
	key = strings.TrimSpace(key)
	return key != "" && key != "[trusted=yes]" &&
		!strings.HasPrefix(key, "https://") && !strings.HasPrefix(key, "http://")
}

// deploySSHKeyRefs returns the sshAuthorizedKeysFiles paths the template names.
// They are the only host-file inputs besides additionalFiles an overlay template
// can have: overlay mode rejects provisioning scripts and cloud-init.
func deploySSHKeyRefs(t *config.ImageTemplate) []string {
	var refs []string
	for _, u := range t.SystemConfig.Users {
		for _, f := range u.SSHAuthorizedKeysFiles {
			if f != "" {
				refs = append(refs, f)
			}
		}
	}
	return refs
}

// deploySSHKeyFiles returns the absolute paths of the merged template's SSH key
// files. Loading resolved the relative ones to absolute paths; they are staged
// with the templates so the target resolves the same relative references.
func deploySSHKeyFiles(t *config.ImageTemplate) []string {
	var files []string
	for _, p := range deploySSHKeyRefs(t) {
		if filepath.IsAbs(p) {
			files = append(files, p)
		}
	}
	return files
}

// deployAdditionalFiles returns the absolute paths of the template's
// additionalFiles. Absolute local paths are rejected: they would name a file on
// the target, not the one here.
func deployAdditionalFiles(t *config.ImageTemplate, chainPaths []string) ([]string, error) {
	var files []string
	for _, f := range t.SystemConfig.AdditionalFiles {
		if f.Local == "" {
			continue
		}
		if filepath.IsAbs(f.Local) {
			return nil, fmt.Errorf("additionalFiles local path %q is absolute; deploy only copies paths relative "+
				"to the template", f.Local)
		}
		path, found := config.ResolveTemplateRelativePath(chainPaths, f.Local)
		if !found {
			return nil, fmt.Errorf("additionalFiles local path %q not found relative to the template", f.Local)
		}
		// A directory would be copied whole, with whatever else it holds, and apply
		// copies single files only.
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("additionalFiles local path %q must be a regular file", f.Local)
		}
		files = append(files, path)
	}
	return files, nil
}

// stageDeployFiles fills stageDir with symlinks (tar -h copies their targets)
// and the generated global config.
func stageDeployFiles(stageDir, root string, files []string) error {
	exe, err := deployExecutable()
	if err != nil {
		return fmt.Errorf("locating the image-composer-tool binary: %w", err)
	}
	configDir, err := config.ConfigDir()
	if err != nil {
		return fmt.Errorf("locating the config directory: %w", err)
	}
	links := map[string]string{"image-composer-tool": exe, "config": configDir}
	for _, f := range files {
		rel, err := filepath.Rel(root, f)
		if err != nil {
			return fmt.Errorf("staging %s: %w", f, err)
		}
		links[filepath.Join("templates", rel)] = f
	}
	for name, target := range links {
		link := filepath.Join(stageDir, name)
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			return fmt.Errorf("staging %s: %w", name, err)
		}
		if err := os.Symlink(target, link); err != nil {
			return fmt.Errorf("staging %s: %w", name, err)
		}
	}
	return writeDeployGlobalConfig(filepath.Join(stageDir, "image-composer-tool.yml"))
}

// writeDeployGlobalConfig writes this run's global config with its directories
// made relative to the deploy directory on the target. Settings that name
// local files or credentials are dropped.
func writeDeployGlobalConfig(path string) error {
	gc := *config.Global()
	gc.ConfigDir, gc.CacheDir, gc.WorkDir, gc.TempDir = "./config", "./cache", "./workspace", "./tmp"
	if gc.Logging.File != "" {
		// A subdirectory, so the file cannot collide with the binary or the
		// generated config, which sit at the top of the deploy directory.
		gc.Logging.File = "./logs/" + filepath.Base(gc.Logging.File)
	}
	gc.AI = config.AIConfig{}
	gc.OEPInstaller = config.OEPInstallerGlobalConfig{}
	if err := gc.SaveGlobalConfig(path); err != nil {
		return fmt.Errorf("writing deploy global config: %w", err)
	}
	return nil
}

// commonDir returns the deepest directory containing all the absolute paths.
func commonDir(paths []string) string {
	dir := filepath.Dir(paths[0])
	for _, p := range paths[1:] {
		for dir != filepath.Dir(dir) && !strings.HasPrefix(p, dir+string(filepath.Separator)) {
			dir = filepath.Dir(dir)
		}
	}
	return dir
}
