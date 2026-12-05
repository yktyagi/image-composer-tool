package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/open-edge-platform/image-composer-tool/internal/cache"
	"github.com/open-edge-platform/image-composer-tool/internal/config"
	"github.com/open-edge-platform/image-composer-tool/internal/provider"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/runctx"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/shell"
	"github.com/spf13/cobra"
)

var (
	applyDryRun     bool // --dry-run: inspect, resolve and preflight only; change nothing
	applyCleanCache bool // --clean-cache: delete downloaded packages before resolving

	// applyGeteuid is the seam for the root check so tests can run unprivileged.
	applyGeteuid = os.Geteuid
)

// errApplyDryRun is handed to PostProcess after a dry run so the overlay pipeline
// treats the run as incomplete: it releases state without finalizing anything.
var errApplyDryRun = errors.New("dry run: no changes applied")

// createApplyCommand creates the apply subcommand.
func createApplyCommand() *cobra.Command {
	applyCmd := &cobra.Command{
		Use:   "apply [flags] TEMPLATE_FILE",
		Short: "Apply an overlay template to the running system",
		Long: `Apply an overlay-mode image template to the machine this command runs on.

The running system is used as the baseline: the template's packages, kernel,
GRUB settings, users, configurations and additional files are installed in
place, exactly as "build" would apply them to a baseline image. baseline.source
and disk sizing in the template are ignored. A reboot is needed afterwards to
activate kernel, initramfs or GRUB changes.

Run it only on the machine you mean to change. --dry-run does not modify the
system: it downloads and resolves packages into ICT's cache and shows the package
plan and preflight result.`,
		Args:              cobra.ExactArgs(1),
		RunE:              executeApply,
		SilenceUsage:      true, // a failed apply should show the error, not the help text
		ValidArgsFunction: templateFileCompletion,
	}
	applyCmd.Flags().BoolVar(&applyDryRun, "dry-run", false,
		"Inspect the system, resolve packages and run preflight checks, then stop without modifying the system")
	applyCmd.Flags().BoolVar(&applyCleanCache, "clean-cache", false,
		"Delete the downloaded packages in ICT's package cache first, so every package is downloaded again")
	return applyCmd
}

// executeApply loads the template and runs the provider's overlay pipeline
// against the running system.
func executeApply(cmd *cobra.Command, args []string) error {
	if applyGeteuid() != 0 {
		return fmt.Errorf("apply modifies the running system and must be run as root (use sudo)")
	}
	template, err := config.LoadAndMergeTemplate(args[0])
	if err != nil {
		return fmt.Errorf("loading and merging template: %w", err)
	}
	if err := checkApplyTemplate(template); err != nil {
		return err
	}
	if applyCleanCache {
		if _, err := cache.Clean(cache.CleanOptions{CleanPackages: true}); err != nil {
			return fmt.Errorf("cleaning the package cache: %w", err)
		}
	}
	template.ApplyToHost = true
	// Like build, hand the temp dir (GPG keys, repo metadata) back to the sudo user,
	// so a dry run on a developer machine leaves no root-owned ./tmp behind.
	defer restoreTempDirOwnership()

	parentCtx := cmd.Context()
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	// Same signal handling as build: a cancellable ctx for the shell and run
	// scopes, a cleanup coordinator, and a backstop that runs it after a signal.
	ctx, cancelCtx := context.WithCancel(parentCtx)
	defer cancelCtx()
	defer shell.SetContext(ctx)()
	defer runctx.SetContext(ctx)()
	coord := runctx.New()
	runctx.Set(coord)
	defer runctx.Clear()
	defer runSignalBackstop(parentCtx, coord, "apply")

	err = runApply(parentCtx, template)
	if parentCtx.Err() != nil {
		return fmt.Errorf("apply cancelled: %w", parentCtx.Err())
	}
	if err != nil {
		return err
	}
	msg := "Apply complete. Reboot to activate any kernel, initramfs or GRUB changes."
	if applyDryRun {
		msg = "Dry run complete: nothing was installed or changed on the system " +
			"(packages may have been downloaded into the ICT cache)."
	}
	if _, err := fmt.Fprintln(cmd.OutOrStdout(), msg); err != nil {
		return fmt.Errorf("writing result: %w", err)
	}
	return nil
}

// checkApplyTemplate rejects templates apply cannot install on a running system.
func checkApplyTemplate(template *config.ImageTemplate) error {
	if !template.IsOverlayMode() {
		return fmt.Errorf("apply requires an overlay-mode template: set baseline.mode to %q", config.BaselineModeOverlay)
	}
	// A live kernel swap purges the running kernel before its replacement is
	// installed and verified; a failure in between can leave nothing to boot.
	if p := template.OverlayPolicy; p != nil && p.ReplaceKernel != nil {
		return fmt.Errorf("apply does not support overlayPolicy.replaceKernel: it would remove the running " +
			"kernel before the replacement is verified; use allowKernelUpgrade, or build an image instead")
	}
	return nil
}

// runApply drives the provider phases. PostProcess always runs so any state set
// up by PreProcess is released, even after a signal; a dry run stops after
// PreProcess.
func runApply(parentCtx context.Context, template *config.ImageTemplate) error {
	target := template.Target
	p, err := initProvider(target.OS, target.Dist, target.Arch)
	if err != nil {
		return fmt.Errorf("initializing provider failed: %w", err)
	}
	if !provider.SupportsOverlay(p, target.Dist, target.Arch) {
		return fmt.Errorf("apply is not supported for target %s/%s/%s: the provider has no overlay support",
			target.OS, target.Dist, target.Arch)
	}

	runErr := p.PreProcess(template)
	if runErr != nil {
		runErr = fmt.Errorf("pre-processing failed: %w", runErr)
	} else if applyDryRun {
		runErr = errApplyDryRun
	} else if ctxErr := parentCtx.Err(); ctxErr != nil {
		// Cancelled before anything was installed: do not start modifying the system.
		runErr = fmt.Errorf("apply cancelled before installing: %w", ctxErr)
	} else if err := p.BuildImage(template); err != nil {
		runErr = fmt.Errorf("apply failed: %w", err)
	}

	postErr := postProcess(parentCtx, p, template, runErr)
	if postErr != nil && postErr != runErr { //nolint:errorlint // identity is intentional, as in executeBuild
		return fmt.Errorf("post-processing failed: %w", postErr)
	}
	if errors.Is(runErr, errApplyDryRun) {
		return nil
	}
	return runErr
}
