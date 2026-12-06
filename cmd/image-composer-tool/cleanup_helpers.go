package main

import (
	"context"
	"path/filepath"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
	"github.com/open-edge-platform/image-composer-tool/internal/provider"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/logger"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/runctx"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/shell"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/system"
)

// runSignalBackstop runs the cleanup coordinator when a signal cancelled the
// operation (parentCtx.Err() != nil); on a normal return the structured unwind
// already reaped everything, so it does nothing.
func runSignalBackstop(parentCtx context.Context, coord *runctx.Coordinator, op string) {
	if parentCtx.Err() == nil {
		return // normal-return path — structured unwind already reaped everything
	}
	log := logger.Logger()
	log.Warnf("%s cancelled by signal (%v), running backstop cleanup", op, parentCtx.Err())
	residual := coord.Run(context.Background())
	if len(residual) == 0 {
		log.Infof("%s cleanup complete", op)
		return
	}
	log.Errorf("%s: residual cleanup issues (%d):", op, len(residual))
	for _, item := range residual {
		log.Errorf("  - %s", item)
	}
	log.Warnf("%s: some resources may still be held; consider running "+
		"'mount | grep %s' and 'losetup -l' to identify leftovers",
		op, workspaceDirForResidualHint())
}

// postProcess runs p.PostProcess for both build and apply. When a signal already
// cancelled parentCtx it runs under a detached ctx bounded by
// postProcessCleanupBudget, so cleanup is not cut short by the cancellation.
func postProcess(parentCtx context.Context, p provider.Provider, template *config.ImageTemplate, runErr error) error {
	if parentCtx.Err() == nil {
		return p.PostProcess(template, runErr)
	}
	postCtx, postCancel := context.WithTimeout(context.Background(), postProcessCleanupBudget)
	defer postCancel()
	defer shell.SetContext(postCtx)()
	defer runctx.SetContext(postCtx)()
	return p.PostProcess(template, runErr)
}

// restoreTempDirOwnership hands config.TempDir() back to the invoking sudo user.
// It resolves the dir to an absolute path so ChownDirTreeToSudoUser's refusal to
// chown the system temp dir applies.
func restoreTempDirOwnership() {
	log := logger.Logger()
	tempDirPath, err := filepath.Abs(config.TempDir())
	if err != nil {
		log.Warnf("skipping temp ownership restore: resolving temp directory: %v", err)
	} else if err := system.ChownDirTreeToSudoUser(tempDirPath); err != nil {
		log.Warnf("could not fully restore temp directory ownership to invoking user: %v", err)
	}
}
