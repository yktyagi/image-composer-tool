package overlay

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/open-edge-platform/image-composer-tool/internal/config"
	"github.com/open-edge-platform/image-composer-tool/internal/image/imageos"
	"github.com/open-edge-platform/image-composer-tool/internal/utils/shell"
)

// baselinePasswdPath is the in-image path to the account database read to detect
// whether a requested overlay user already exists in the baseline.
const baselinePasswdPath = "/etc/passwd"

// createUsersFn is the seam over create mode's user provisioning, so the overlay
// user stage's mount/create orchestration is unit-testable without root or a real
// chroot. Production uses imageos.CreateUsers; tests override it.
var createUsersFn = imageos.CreateUsers

// ValidateOverlayUsers fails the build when a user requested by the template's
// systemConfig.users already exists in the baseline image. An overlay adds users
// onto an existing baseline; re-declaring an account that the baseline already
// ships is ambiguous (it would silently collide with a different UID/home/shell),
// so it is rejected up front — during Preprocess, before any package install or
// resize mutates the copied baseline.
//
// It reads the baseline's /etc/passwd through resolveInRoot so a symlinked passwd
// stays confined to rootMount and cannot escape onto the host filesystem, mirroring
// how readOSRelease reads os-release. A template declaring no users is a no-op.
//
// When template.ApplyToHost is set, users that already exist at rootMount are
// instead removed from template.SystemConfig.Users (and logged), so only the
// missing ones are validated and created.
func ValidateOverlayUsers(template *config.ImageTemplate, rootMount string) error {
	if template == nil {
		return fmt.Errorf("overlay users: template cannot be nil")
	}
	users := template.GetUsers()
	if len(users) == 0 {
		return nil
	}
	if strings.TrimSpace(rootMount) == "" {
		return fmt.Errorf("overlay users: baseline root mount path cannot be empty")
	}

	// `apply` targets the running system, which may already carry the accounts a
	// previous apply of the same template created. Leave those unchanged instead of
	// rejecting the re-run; only the remaining users are validated and created.
	if template.ApplyToHost {
		if err := dropExistingUsers(template, rootMount); err != nil {
			return err
		}
		if users = template.GetUsers(); len(users) == 0 {
			return nil
		}
	}

	if err := assertNoBaselineUserConflicts(users, rootMount); err != nil {
		return err
	}

	log.Infof("Overlay users: %d requested user(s) validated against baseline; no conflicts", len(users))
	return nil
}

// dropExistingUsers removes from the template every requested user that already
// exists at rootMount, logging each one as left unchanged.
func dropExistingUsers(template *config.ImageTemplate, rootMount string) error {
	existing, err := readBaselineUsernames(rootMount)
	if err != nil {
		return fmt.Errorf("overlay users: failed to read account database: %w", err)
	}
	var keep []config.UserConfig
	for _, u := range template.SystemConfig.Users {
		name := strings.TrimSpace(u.Name)
		_, inPasswd := existing[name]
		known := inPasswd
		if !known {
			// Accounts from a directory service (LDAP, NIS) are not in /etc/passwd but
			// useradd still sees them, so ask the system's account lookup too.
			if known, err = hostAccountLookup(name); err != nil {
				return fmt.Errorf("overlay users: looking up account %q: %w", name, err)
			}
		}
		if known {
			log.Warnf("Overlay users: %q already exists on this system; leaving it unchanged "+
				"(its password, groups and SSH keys are not updated)", name)
			continue
		}
		keep = append(keep, u)
	}
	template.SystemConfig.Users = keep
	return nil
}

// hostAccountLookup reports whether the running system knows an account of that
// name through any of its account sources. Tests replace it.
var hostAccountLookup = lookupHostAccount

// lookupHostAccount runs getent: it exits 2 when the name is not found, which is
// a missing account; any other failure is a failed lookup, not a missing account.
func lookupHostAccount(name string) (bool, error) {
	// getent reads an all-digit key as a UID (`getent passwd 0` finds root), not as
	// a name, so such a name cannot be looked up this way; useradd decides on it.
	if strings.Trim(name, "0123456789") == "" {
		return false, nil
	}
	_, err := shell.ExecCmdSilent("getent passwd "+shell.QuoteArg(name), false, shell.HostPath, nil)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 2 {
		return false, nil
	}
	return false, err
}

// assertNoBaselineUserConflicts returns an error naming every requested user that
// already exists in the baseline account database at rootMount. It is the shared
// guard behind both the Preprocess validation and the immediately-before-creation
// re-check, so a name present in the baseline can never be provisioned "over".
func assertNoBaselineUserConflicts(users []config.UserConfig, rootMount string) error {
	existing, err := readBaselineUsernames(rootMount)
	if err != nil {
		return fmt.Errorf("overlay users: failed to read baseline account database: %w", err)
	}

	var conflicts []string
	for _, u := range users {
		name := strings.TrimSpace(u.Name)
		if name == "" {
			continue
		}
		if _, ok := existing[name]; ok {
			conflicts = append(conflicts, name)
		}
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("overlay users: cannot add user(s) %s: already present in the baseline image; "+
			"an overlay cannot redefine a baseline account — remove them from systemConfig.users",
			strings.Join(conflicts, ", "))
	}
	return nil
}

// readBaselineUsernames parses the baseline /etc/passwd and returns the set of
// usernames it defines. The passwd path is resolved inside rootMount so a symlink
// cannot redirect the read outside the baseline root.
func readBaselineUsernames(rootMount string) (map[string]struct{}, error) {
	hostPath, err := resolveInRoot(rootMount, baselinePasswdPath)
	if err != nil {
		return nil, fmt.Errorf("resolving %s under %s: %w", baselinePasswdPath, rootMount, err)
	}

	// Read the whole file (passwd is small) rather than streaming it, mirroring how
	// readOSRelease consumes a resolved-in-root file and avoiding a deferred Close
	// whose error would have to be threaded back on this read-only path.
	data, err := os.ReadFile(hostPath)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", hostPath, err)
	}

	names := make(map[string]struct{})
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// passwd format: name:passwd:uid:gid:gecos:home:shell — the username is the
		// first colon-separated field.
		name := line
		if idx := strings.IndexByte(line, ':'); idx >= 0 {
			name = line[:idx]
		}
		if name != "" {
			names[name] = struct{}{}
		}
	}
	return names, nil
}

// RunOverlayUsers provisions the template's systemConfig.users into the mounted
// baseline root, reusing create mode's user-creation logic (imageos.CreateUsers):
// useradd, password/hash handling, group and sudo membership, and startup-script
// wiring. It is a no-op when the template declares no users.
//
// It re-checks the baseline account database immediately before creating, not just
// in Preprocess: package installation runs between that gate and this stage, and a
// package maintainer script can create a service account with a requested name.
// create mode's useradd treats an already-existing account as non-fatal and would
// then reset its password/groups/shell — so an account that appeared after the
// preflight check must fail the build here rather than be silently modified.
//
// The kernel pseudo-filesystems are mounted for the duration (so useradd and its
// PAM/maintainer helpers behave as on a live system) and torn down on every return
// path, matching RunOverlayConfigurations.
func RunOverlayUsers(template *config.ImageTemplate, rootMount string) (err error) {
	if template == nil {
		return fmt.Errorf("overlay users: template cannot be nil")
	}
	if len(template.GetUsers()) == 0 {
		log.Debug("Overlay users: no users to create")
		return nil
	}
	if strings.TrimSpace(rootMount) == "" {
		return fmt.Errorf("overlay users: baseline root mount path cannot be empty")
	}

	// On the running system an account that already exists is left unchanged, as in
	// Preprocess, including one a package maintainer script created during the
	// install: failing here would abort after the packages have changed.
	if template.ApplyToHost {
		if err = dropExistingUsers(template, rootMount); err != nil {
			return err
		}
		if len(template.GetUsers()) == 0 {
			log.Debug("Overlay users: every requested user already exists; nothing to create")
			return nil
		}
	}

	// Authoritative conflict gate, evaluated against the post-install baseline so a
	// package-created account with a requested name fails instead of being modified.
	if err = assertNoBaselineUserConflicts(template.GetUsers(), rootMount); err != nil {
		return err
	}

	log.Infof("Overlay users: creating %d user(s) in %s", len(template.GetUsers()), rootMount)

	// Mount the pseudo-filesystems so chrooted account tooling behaves as on a live
	// system, and tear them down on every return path.
	if err = mountSysfs(rootMount); err != nil {
		if uerr := umountSysfs(rootMount); uerr != nil {
			log.Warnf("Overlay users: rollback after failed sysfs mount also failed: %v", uerr)
		}
		return fmt.Errorf("overlay users: failed to mount pseudo-filesystems into %s: %w", rootMount, err)
	}
	defer func() {
		if uerr := umountSysfs(rootMount); uerr != nil {
			log.Errorf("Overlay users: failed to unmount pseudo-filesystems from %s: %v", rootMount, uerr)
			recordCleanupError(&err, fmt.Errorf("failed to unmount pseudo-filesystems from %s: %w", rootMount, uerr))
		}
	}()

	if cerr := createUsersFn(rootMount, template); cerr != nil {
		if template.ApplyToHost {
			// The next run leaves an account that exists alone, so one that was created
			// but not given its keys or sudo access would stay that way.
			return fmt.Errorf("overlay users: user creation failed: %w; an account created before the failure "+
				"may be incomplete, and a rerun leaves an existing account unchanged, so remove it (userdel) "+
				"before running apply again", cerr)
		}
		return fmt.Errorf("overlay users: user creation failed: %w", cerr)
	}

	log.Infof("Overlay users: %d user(s) created", len(template.GetUsers()))
	return nil
}
