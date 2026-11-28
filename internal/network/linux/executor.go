package linux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/execx"
	"github.com/pgsty/barn/internal/network/subnet"
)

type Executor struct {
	// InUse, when set, refuses uninstall while the deployment still has
	// live or recorded VMs.
	InUse func(context.Context) error
	// VerifyAttach, required when applying an install, proves that a non-root
	// VM can attach a tap device to barn0 via qemu-bridge-helper.
	VerifyAttach  func(ctx context.Context, helper string) error
	User          execx.Runner
	Root          execx.Runner
	StagingParent string
	Progress      activity.Reporter
}

type InstallReport struct {
	Plan     Plan              `json:"plan"`
	Applied  bool              `json:"applied"`
	Checks   map[string]string `json:"checks,omitempty"`
	Warnings []string          `json:"warnings,omitempty"`
}

type UninstallReport struct {
	Plan    UninstallPlan     `json:"plan"`
	Applied bool              `json:"applied"`
	Checks  map[string]string `json:"checks,omitempty"`
}

// ErrInstallRolledBack means installation failed after mutation began, but
// the executor verified that its owned host changes were removed/restored.
var ErrInstallRolledBack = errors.New("installing the Barn network failed and was rolled back")

// ErrNoHostChanges marks a failure that stopped before modifying host network
// files or configuration.
var ErrNoHostChanges = errors.New("host network unchanged")

type unchangedError struct{ err error }

func (e unchangedError) Error() string        { return e.err.Error() }
func (e unchangedError) Unwrap() error        { return e.err }
func (e unchangedError) Is(target error) bool { return target == ErrNoHostChanges }

func noHostChanges(err error) error {
	if err == nil {
		return nil
	}
	return unchangedError{err: err}
}

func (e Executor) validate() error {
	if e.User == nil || e.Root == nil {
		return errors.New("linux network executor requires user and privileged runners")
	}
	return nil
}

func (e Executor) PlanInstallConfig(ctx context.Context, config Config) (Plan, error) {
	if err := e.validate(); err != nil {
		return Plan{}, err
	}
	facts, err := DiscoverFacts(ctx, e.User, e.Root)
	if err != nil {
		return Plan{}, err
	}
	return NewInstallPlan(facts, config)
}

func stagedFileDigest(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return "", fmt.Errorf("staged network source is unsafe: %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return fileDigest(string(data)), nil
}

func (e Executor) installTarget(ctx context.Context, targetPath string, target StagedTarget) error {
	digest, err := stagedFileDigest(target.Source)
	if err != nil {
		return err
	}
	if digest != target.SHA256 || target.Owner != "root:root" {
		return fmt.Errorf("staged target identity mismatch: %s", targetPath)
	}
	_, err = e.Root.Run(ctx, "/usr/bin/install", "-o", "root", "-g", "root", "-m", target.Mode, target.Source, targetPath)
	return err
}

func (e Executor) waitBridge(ctx context.Context, config Config) error {
	expected := config.HostAddress + "/24"
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		result, err := e.User.Run(ctx, "/usr/sbin/ip", "-4", "-o", "address", "show", "dev", BridgeName)
		if err == nil && strings.Contains(string(result.Stdout), expected) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("barn0 did not acquire %s", expected)
}

func (e Executor) runInstallPhases(ctx context.Context, phases []CommandPhase, persistOnly bool, config Config) error {
	for _, phase := range phases {
		isPersist := phase.Name == "persist-after-attach-verification"
		if isPersist != persistOnly {
			continue
		}
		for _, command := range phase.Commands {
			if command.Binary == "/usr/bin/networkctl" && len(command.Args) == 2 && command.Args[0] == "reconfigure" {
				if err := e.waitBridge(ctx, config); err != nil {
					return err
				}
			}
			if _, err := e.Root.Run(ctx, command.Binary, command.Args...); err != nil {
				return fmt.Errorf("install phase %s: %w", phase.Name, err)
			}
		}
	}
	return nil
}

func (e Executor) InstallConfig(ctx context.Context, config Config, apply bool) (_ InstallReport, returnErr error) {
	steps := activity.Steps{Reporter: e.Progress, Phase: "network"}
	steps.Start("plan", "checking", "checking network ownership and installation plan")
	defer func() { steps.Fail(returnErr) }()
	plan, err := e.PlanInstallConfig(ctx, config)
	if err != nil {
		return InstallReport{}, noHostChanges(err)
	}
	report := InstallReport{Plan: plan, Checks: make(map[string]string)}
	if layout, layoutErr := subnet.Parse(config.CIDR); layoutErr == nil {
		if warning := layout.Warning(); warning != "" {
			report.Warnings = []string{warning}
		}
	}
	if !apply {
		steps.Done("planned", "installation plan reviewed; no changes applied")
		return report, nil
	}
	if e.VerifyAttach == nil {
		return report, noHostChanges(errors.New("linux network executor requires a bridge-attach verifier"))
	}
	steps.Done("ok", "installation plan checked")
	steps.Start("files", "installing", "installing bridge and helper configuration")
	parent := e.StagingParent
	if parent == "" {
		parent = os.TempDir()
	}
	staging, err := os.MkdirTemp(parent, "barn-linux-network-")
	if err != nil {
		return report, noHostChanges(err)
	}
	if err := os.Chmod(staging, 0o700); err != nil {
		return report, noHostChanges(err)
	}
	defer func() {
		if err := os.RemoveAll(staging); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("remove Linux network staging: %w", err))
		}
	}()
	staged, err := StageInstallPlan(plan, staging)
	if err != nil {
		return report, noHostChanges(err)
	}
	for _, directory := range plan.Directories {
		if directory.Owner != "root:root" {
			return report, noHostChanges(fmt.Errorf("unexpected directory owner in Linux network plan: %s", directory.Path))
		}
	}
	for _, directory := range plan.Directories {
		if _, err := e.Root.Run(ctx, "/usr/bin/install", "-d", "-o", "root", "-g", "root", "-m", directory.Mode, directory.Path); err != nil {
			return report, err
		}
	}
	stateTarget := staged.Targets[StatePath]
	if err := e.installTarget(ctx, StatePath, stateTarget); err != nil {
		return report, err
	}
	for _, file := range plan.Files {
		if file.Path == StatePath {
			continue
		}
		if err := e.installTarget(ctx, file.Path, staged.Targets[file.Path]); err != nil {
			return report, err
		}
	}
	steps.Done("installed", "bridge and helper configuration installed")
	steps.Start("bridge", "starting", "starting barn0 and waiting for its address")
	if err := e.runInstallPhases(ctx, plan.Phases, false, config); err != nil {
		return e.rollbackInstall(report, err)
	}
	if err := e.waitBridge(ctx, config); err != nil {
		return e.rollbackInstall(report, err)
	}
	steps.Done("ready", "barn0 "+config.HostAddress+"/24")
	steps.Start("helper", "checking", "testing that a non-root VM can attach to barn0")
	if err := e.VerifyAttach(ctx, plan.Manifest.HelperPath); err != nil {
		return e.rollbackInstall(report, fmt.Errorf("test that a non-root VM can attach to barn0: %w", err))
	}
	steps.Done("ready", "non-root VM attachment verified")
	steps.Start("persistence", "applying", "enabling the verified network configuration")
	if err := e.runInstallPhases(ctx, plan.Phases, true, config); err != nil {
		return e.rollbackInstall(report, err)
	}
	// The non-persistence phases are intentionally idempotent and ran twice;
	// this also exercises repeated reload/reconfigure without recapturing state.
	report.Applied = true
	steps.Done("applied", "network configuration persisted")
	report.Checks["bridge"] = "barn0 " + config.HostAddress + "/24"
	report.Checks["helper-attach"] = "a non-root test VM attached to barn0"
	return report, nil
}

func (e Executor) rollbackInstall(report InstallReport, installErr error) (InstallReport, error) {
	steps := activity.Steps{Reporter: e.Progress, Phase: "network"}
	steps.Start("rollback", "restoring", "rolling back the partial installation")
	e.Progress = nil // Nested uninstall stages belong to the rollback row.
	rollbackContext, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rollback, rollbackErr := e.Uninstall(rollbackContext, true)
	if rollbackErr != nil || !rollback.Applied {
		if rollbackErr == nil {
			rollbackErr = errors.New("rollback did not report an applied uninstall")
		}
		steps.Fail(rollbackErr)
		return report, fmt.Errorf("%w; automatic rollback also failed: %v", installErr, rollbackErr)
	}
	steps.Done("restored", "partial installation rolled back")
	return report, fmt.Errorf("%w: %w", ErrInstallRolledBack, installErr)
}

func (e Executor) currentUninstallFacts(ctx context.Context, manifest Manifest) (UninstallFacts, error) {
	currentFiles := make(map[string]string, len(manifest.Files))
	for path := range manifest.Files {
		data, err := os.ReadFile(path)
		if err != nil {
			return UninstallFacts{}, err
		}
		currentFiles[path] = string(data)
	}
	facts, err := discoverFacts(ctx, e.User, e.Root, false)
	if err != nil {
		return UninstallFacts{}, err
	}
	currentHelper := Override{Owner: "root", Group: facts.Helper.Group, Mode: fmt.Sprintf("%04o", facts.Helper.Mode)}
	membersResult, err := e.User.Run(ctx, "/usr/sbin/ip", "-o", "link", "show", "master", BridgeName)
	if err != nil {
		return UninstallFacts{}, err
	}
	members := make([]string, 0)
	for _, line := range strings.Split(strings.TrimSpace(string(membersResult.Stdout)), "\n") {
		if line != "" {
			members = append(members, line)
		}
	}
	var safety *NetworkdActivationSafety
	if ManifestBackend(manifest) == BackendNetworkd {
		links, linkErr := discoverNetworkdLinks(ctx, e.User, "/sys/class/net")
		if linkErr != nil {
			return UninstallFacts{}, linkErr
		}
		checked := inspectNetworkdActivation(networkdConfigurationDirectories, links, manifest.Files, true)
		safety = &checked
	}
	return UninstallFacts{BridgeMembers: members, CurrentFiles: currentFiles, CurrentHelper: currentHelper, CurrentOverride: facts.Helper.Override, NetworkdSafety: safety}, nil
}

func (e Executor) PlanUninstall(ctx context.Context) (UninstallPlan, Manifest, error) {
	if err := e.validate(); err != nil {
		return UninstallPlan{}, Manifest{}, err
	}
	facts, err := discoverFacts(ctx, e.User, e.Root, false)
	if err != nil {
		return UninstallPlan{}, Manifest{}, err
	}
	if facts.ExistingManifest == nil {
		return UninstallPlan{}, Manifest{}, errors.New("the Barn network is not installed")
	}
	manifest := *facts.ExistingManifest
	uninstallFacts, err := e.currentUninstallFacts(ctx, manifest)
	if err != nil {
		return UninstallPlan{}, Manifest{}, err
	}
	plan, err := NewUninstallPlan(manifest, uninstallFacts)
	return plan, manifest, err
}

func (e Executor) rootUnlink(ctx context.Context, path string) error {
	_, err := e.Root.Run(ctx, "/usr/bin/unlink", path)
	return err
}

func (e Executor) rootRmdir(ctx context.Context, path string) error {
	if _, err := e.Root.Run(ctx, "/usr/bin/rmdir", path); err != nil {
		if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return nil
}

func (e Executor) Uninstall(ctx context.Context, apply bool) (_ UninstallReport, returnErr error) {
	steps := activity.Steps{Reporter: e.Progress, Phase: "network"}
	steps.Start("plan", "checking", "checking ownership and network removal plan")
	defer func() { steps.Fail(returnErr) }()
	plan, manifest, err := e.PlanUninstall(ctx)
	if err != nil {
		return UninstallReport{}, err
	}
	report := UninstallReport{Plan: plan, Checks: make(map[string]string)}
	if !apply {
		steps.Done("planned", "removal plan reviewed; no changes applied")
		return report, nil
	}
	if e.InUse != nil {
		if err := e.InUse(ctx); err != nil {
			return report, fmt.Errorf("will not remove the Barn network: %w", err)
		}
	}
	// Re-run all ownership/member/hash checks immediately before mutation.
	uninstallFacts, err := e.currentUninstallFacts(ctx, manifest)
	if err != nil {
		return report, err
	}
	plan, err = NewUninstallPlan(manifest, uninstallFacts)
	if err != nil {
		return report, err
	}
	report.Plan = plan
	steps.Done("ok", "ownership verified; removal plan checked")
	if ManifestBackend(manifest) == BackendNetworkManager {
		return e.applyNetworkManagerUninstall(ctx, report, plan, &steps)
	}
	return e.applyNetworkdUninstall(ctx, report, plan, &steps)
}

func (e Executor) runUninstallPhase(ctx context.Context, phase CommandPhase) error {
	for _, command := range phase.Commands {
		if _, err := e.Root.Run(ctx, command.Binary, command.Args...); err != nil {
			return fmt.Errorf("uninstall phase %s: %w", phase.Name, err)
		}
	}
	return nil
}

func (e Executor) restorePlannedFiles(ctx context.Context, files []File) error {
	for _, file := range files {
		staging, err := os.MkdirTemp(e.StagingParent, "barn-bridge-restore-")
		if err != nil {
			return err
		}
		source := filepath.Join(staging, filepath.Base(file.Path))
		if err := os.WriteFile(source, []byte(file.Content), 0o600); err != nil {
			_ = os.RemoveAll(staging)
			return err
		}
		ownerParts := strings.Split(file.Owner, ":")
		if len(ownerParts) != 2 {
			_ = os.RemoveAll(staging)
			return errors.New("restore file ownership is invalid")
		}
		_, installErr := e.Root.Run(ctx, "/usr/bin/install", "-o", ownerParts[0], "-g", ownerParts[1], "-m", file.Mode, source, file.Path)
		cleanupErr := os.RemoveAll(staging)
		if installErr != nil {
			return installErr
		}
		if cleanupErr != nil {
			return fmt.Errorf("remove Linux bridge-restore staging: %w", cleanupErr)
		}
	}
	return nil
}

func (e Executor) applyNetworkdUninstall(ctx context.Context, report UninstallReport, plan UninstallPlan, steps *activity.Steps) (UninstallReport, error) {
	steps.Start("bridge", "removing", "removing barn0 and its network definitions")
	unlinkedUnits := map[string]bool{}
	for _, phase := range plan.Phases {
		if phase.Name == "reload-after-network-file-removal" {
			for _, path := range plan.RemoveFiles {
				if path == NetDevPath || path == NetworkPath {
					if err := e.rootUnlink(ctx, path); err != nil {
						return report, err
					}
					unlinkedUnits[path] = true
				}
			}
		}
		if err := e.runUninstallPhase(ctx, phase); err != nil {
			return report, err
		}
	}
	steps.Done("removed", "barn0 and network definitions removed")
	steps.Start("restore", "restoring", "restoring helper permissions and host configuration")
	if err := e.restorePlannedFiles(ctx, plan.RestoreFiles); err != nil {
		return report, err
	}
	steps.Done("restored", "helper and host configuration restored")
	steps.Start("files", "removing", "removing owned state and empty directories")
	for _, path := range plan.RemoveFiles {
		if unlinkedUnits[path] {
			continue
		}
		if err := e.rootUnlink(ctx, path); err != nil {
			return report, err
		}
	}
	for _, directory := range plan.RemoveDirectories {
		if err := e.rootRmdir(ctx, directory); err != nil {
			return report, err
		}
	}
	report.Applied = true
	steps.Done("removed", "owned state and directories removed")
	report.Checks["restored"] = "helper, paths and bridge"
	if plan.PreserveNetworkd {
		report.Checks["networkd"] = "left unchanged because exclusive Barn use could not be established"
	} else {
		report.Checks["networkd"] = "restored to its installation prestate"
	}
	return report, nil
}

// applyNetworkManagerUninstall executes the NM-backend uninstall plan exactly:
// delete the owned bridge connection, restore helper prestate, then remove or
// restore the owned files and prune Barn-created directories.
func (e Executor) applyNetworkManagerUninstall(ctx context.Context, report UninstallReport, plan UninstallPlan, steps *activity.Steps) (UninstallReport, error) {
	steps.Start("restore", "restoring", "removing the bridge connection and restoring helper configuration")
	for _, phase := range plan.Phases {
		if err := e.runUninstallPhase(ctx, phase); err != nil {
			return report, err
		}
	}
	if err := e.restorePlannedFiles(ctx, plan.RestoreFiles); err != nil {
		return report, err
	}
	steps.Done("restored", "bridge connection removed and helper configuration restored")
	steps.Start("files", "removing", "removing owned network files and directories")
	for _, path := range plan.RemoveFiles {
		if err := e.rootUnlink(ctx, path); err != nil {
			return report, err
		}
	}
	for _, directory := range plan.RemoveDirectories {
		if err := e.rootRmdir(ctx, directory); err != nil {
			return report, err
		}
	}
	report.Applied = true
	steps.Done("removed", "owned network files and directories removed")
	report.Checks["restored"] = "helper, bridge connection and paths"
	return report, nil
}
