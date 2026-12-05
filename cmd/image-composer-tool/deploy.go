package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/logger"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/shell"
	"github.com/spf13/cobra"
)

// deployRemoteDir is where deploy unpacks on the target, relative to the SSH
// user's home directory. Re-deploys reuse it, so the package cache persists.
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

	// The host and the template path are put on the remote command line, so
	// they are restricted to characters that need no shell quoting.
	deployHostPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@:%-]*$`)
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
on the target, then runs "sudo ./image-composer-tool apply" there and streams the
output. SSH and sudo on the target may prompt for passwords. The target needs
SSH access, sudo and tar. See "apply" for what is changed on the target;
--dry-run changes nothing.`,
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
func executeDeploy(_ *cobra.Command, args []string) (err error) {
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

	sshCmd := deploySSHCommand()
	unpack := fmt.Sprintf("mkdir -p %s && tar -xzf - -C %s", deployRemoteDir, deployRemoteDir)
	copyCmd := fmt.Sprintf("tar -czhf - -C %s . | %s %s", shell.QuoteArg(stageDir), sshCmd, shell.QuoteArg(unpack))
	logger.Logger().Infof("Copying image-composer-tool and %s to %s:%s", leaf, deployHost, deployRemoteDir)
	if err := deployRun(copyCmd); err != nil {
		return fmt.Errorf("copying files to %s: %w", deployHost, err)
	}

	apply := "cd " + deployRemoteDir + " && sudo -E ./image-composer-tool --config image-composer-tool.yml apply "
	if deployDryRun {
		apply += "--dry-run "
	}
	if deployClean {
		apply += "--clean-cache "
	}
	// -t gives sudo a terminal to prompt on and forwards Ctrl-C to the remote apply.
	if err := deployRun(sshCmd + " -t " + shell.QuoteArg(apply+leaf)); err != nil {
		return fmt.Errorf("apply on %s failed: %w", deployHost, err)
	}
	return nil
}

// deploySSHCommand returns the ssh invocation for the target, without a
// remote command.
func deploySSHCommand() string {
	parts := []string{"ssh"}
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
		return "", "", err
	}
	extraFiles, err := deployAdditionalFiles(merged, chainPaths)
	if err != nil {
		return "", "", err
	}
	root := commonDir(append(append([]string{}, chainPaths...), extraFiles...))
	leaf, err = filepath.Rel(root, chainPaths[len(chainPaths)-1])
	if err != nil {
		return "", "", fmt.Errorf("locating template: %w", err)
	}
	leaf = filepath.ToSlash(filepath.Join("templates", leaf))
	if !deployPathPattern.MatchString(leaf) {
		return "", "", fmt.Errorf("template path %q has characters deploy cannot pass to the target; rename it", leaf)
	}

	stageDir, err = os.MkdirTemp("", "ict-deploy-")
	if err != nil {
		return "", "", fmt.Errorf("creating deploy staging directory: %w", err)
	}
	defer func() {
		if err != nil {
			if rmErr := os.RemoveAll(stageDir); rmErr != nil {
				logger.Logger().Warnf("Failed to remove deploy staging directory %s: %v", stageDir, rmErr)
			}
		}
	}()
	if err := stageDeployFiles(stageDir, root, append(chainPaths, extraFiles...)); err != nil {
		return "", "", err
	}
	return stageDir, leaf, nil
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
			return nil, fmt.Errorf("additionalFiles local path %s is absolute; deploy only copies paths relative "+
				"to the template", f.Local)
		}
		path, found := config.ResolveTemplateRelativePath(chainPaths, f.Local)
		if !found {
			return nil, fmt.Errorf("additionalFiles local path %s not found relative to the template", f.Local)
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
		gc.Logging.File = filepath.Base(gc.Logging.File)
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
