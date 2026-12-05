package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
	"github.com/open-edge-platform/image-composer-tool/internal/provider"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/runctx"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/shell"
	"github.com/spf13/cobra"
)

var (
	applyDryRun bool // --dry-run: inspect, resolve and preflight only; change nothing

	// applyGeteuid is the seam for the root check so tests can run unprivileged.
	applyGeteuid = os.Geteuid
	// applyTargetMarker marks a machine as an apply target. apply refuses to
	// modify a machine without it, so a build host or laptop is never changed by
	// accident. It is a var only so tests can point it at a temp file.
	applyTargetMarker = "/etc/ict-target"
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

Only a machine marked as a target is modified: apply refuses to run unless
/etc/ict-target exists, so a build host can never be changed by accident. Mark a
board once with: sudo touch /etc/ict-target
--dry-run is read-only and runs on any machine: it shows the package plan and
preflight result without changing anything.`,
		Args:              cobra.ExactArgs(1),
		RunE:              executeApply,
		SilenceUsage:      true, // a failed apply should show the error, not the help text
		ValidArgsFunction: templateFileCompletion,
	}
	applyCmd.Flags().BoolVar(&applyDryRun, "dry-run", false,
		"Inspect the system, resolve packages and run preflight checks, then stop without changing anything")
	applyCmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Enable verbose output")
	return applyCmd
}

// executeApply loads the template and runs the provider's overlay pipeline
// against the running system.
func executeApply(cmd *cobra.Command, args []string) error {
	template, err := config.LoadAndMergeTemplate(args[0])
	if err != nil {
		return fmt.Errorf("loading and merging template: %w", err)
	}
	if !template.IsOverlayMode() {
		return fmt.Errorf("apply requires an overlay-mode template (baseline.mode: %q)", config.BaselineModeOverlay)
	}
	if applyGeteuid() != 0 {
		return fmt.Errorf("apply modifies the running system and must be run as root (use sudo)")
	}
	if !applyDryRun {
		if err := requireTargetMarker(); err != nil {
			return err
		}
	}
	template.ApplyToHost = true

	parentCtx := cmd.Context()
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	defer shell.SetContext(parentCtx)()
	defer runctx.SetContext(parentCtx)()

	if err := runApply(template); err != nil {
		return err
	}
	if applyDryRun {
		fmt.Fprintln(cmd.OutOrStdout(), "Dry run complete: no changes were made.")
	} else {
		fmt.Fprintln(cmd.OutOrStdout(), "Apply complete. Reboot to activate any kernel, initramfs or GRUB changes.")
	}
	return nil
}

// runApply drives the provider phases. PostProcess always runs so any state set
// up by PreProcess is released; a dry run stops after PreProcess.
func runApply(template *config.ImageTemplate) error {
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
	} else if err := p.BuildImage(template); err != nil {
		runErr = fmt.Errorf("apply failed: %w", err)
	}

	postErr := p.PostProcess(template, runErr)
	if postErr != nil && postErr != runErr { //nolint:errorlint // identity is intentional, as in executeBuild
		return fmt.Errorf("post-processing failed: %w", postErr)
	}
	if errors.Is(runErr, errApplyDryRun) {
		return nil
	}
	return runErr
}

// requireTargetMarker refuses to modify a machine that is not marked as a target.
func requireTargetMarker() error {
	if _, err := os.Stat(applyTargetMarker); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("this machine is not marked as an ICT target (%s missing); refusing to modify it. "+
				"If this really is a target board, run once: sudo touch %s", applyTargetMarker, applyTargetMarker)
		}
		return fmt.Errorf("checking target marker %s: %w", applyTargetMarker, err)
	}
	return nil
}
