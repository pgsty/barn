package linuxvm

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/disk"
	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/image"
	"github.com/pgsty/barn/internal/lock"
	"github.com/pgsty/barn/internal/naming"
	"github.com/pgsty/barn/internal/qemu"
	"github.com/pgsty/barn/internal/snapshot"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/sshconfig"
	"github.com/pgsty/barn/internal/state"
)

// deploymentInfo locates the single global deployment. Its root IS the data root:
// state, nodes, keys, and retained disks all live directly under it.
type deploymentInfo struct {
	Root string
}

func (d deploymentInfo) NodeDir(name string) (string, error) {
	return state.Store{Root: d.Root}.NodeDir(name)
}

func (d deploymentInfo) EnsureNodeDir(name string) (string, error) {
	return state.Store{Root: d.Root}.EnsureNodeDir(name)
}

// Only the home may be an alias. A mismatched record must never select
// a file in a different deployment, even when both have the same node names.
func checkHomeFile(root, recorded, expected string) error {
	if !sameHomeFile(root, recorded, expected) {
		return fmt.Errorf("recorded path %s no longer matches %s in this Barn home", recorded, expected)
	}
	return fsutil.CheckManagedPath(root, expected)
}

func rootDiskPath(root string, node state.NodeState) (string, error) {
	path := filepath.Join(root, "nodes", node.Node, "root.qcow2")
	return path, checkHomeFile(root, node.RootDisk, path)
}

// Return paths for filesystem access without changing the recorded QEMU argv.
func nodeFilesAtRoot(root string, node state.NodeState) (state.NodeState, error) {
	var err error
	node.RootDisk, err = rootDiskPath(root, node)
	if err != nil {
		return state.NodeState{}, err
	}
	dir := filepath.Dir(node.RootDisk)
	seed := filepath.Join(dir, "seed.iso")
	if err := checkHomeFile(root, node.Seed, seed); err != nil {
		return state.NodeState{}, err
	}
	node.Seed = seed
	if node.NVRAM != "" {
		nvram := filepath.Join(dir, "nvram.fd")
		if err := checkHomeFile(root, node.NVRAM, nvram); err != nil {
			return state.NodeState{}, err
		}
		node.NVRAM = nvram
	}
	node.DataDisks = slices.Clone(node.DataDisks)
	for i := range node.DataDisks {
		d := &node.DataDisks[i]
		d.Path, err = dataDiskPath(root, node.Node, *d)
		if err != nil {
			return state.NodeState{}, err
		}
	}
	return node, nil
}

func dataDiskPath(root, node string, disk state.DataDisk) (string, error) {
	if !naming.ValidDiskName(disk.Name) || disk.Name == "root" {
		return "", fmt.Errorf("invalid data disk name %q", disk.Name)
	}
	path := filepath.Join(root, "nodes", node, disk.Name+".qcow2")
	if disk.Persistent && !sameHomeFile(root, disk.Path, path) {
		path = filepath.Join(root, "disks", node, disk.Name, "disk.qcow2")
	}
	return path, checkHomeFile(root, disk.Path, path)
}

// Validate against the original recorded names, including for a moved home.
func validateNodeStorage(node state.NodeState) error {
	serial, err := identity.DiskSerial(node.Node, "root")
	if err != nil {
		return err
	}
	root := qemu.Disk{Path: node.RootDisk, Serial: serial}
	data := make([]qemu.Disk, len(node.DataDisks))
	for i, disk := range node.DataDisks {
		data[i] = qemu.Disk{Path: disk.Path, Serial: disk.Serial}
	}
	if err := node.Invocation.ValidateStorage(root, data, node.Seed, node.NVRAM); err != nil {
		return err
	}
	if node.PendingInvocation.Binary != "" {
		if err := node.PendingInvocation.ValidateStorage(root, data, node.Seed, node.NVRAM); err != nil {
			return fmt.Errorf("next boot: %w", err)
		}
	}
	return nil
}

// sameHomeFile compares a recorded name with a path built from the current
// home. Only the home itself may be reached through a directory alias.
func sameHomeFile(root, recorded, expected string) bool {
	if recorded == expected {
		return true
	}
	relative, err := filepath.Rel(root, expected)
	return err == nil && filepath.IsLocal(relative) && fsutil.RebaseRootAlias(root, recorded, relative) == expected
}

// openDeploymentForRoot resolves an explicit or environment-configured
// deployment root; with create it also ensures the root directory exists.
func openDeploymentForRoot(rawRoot string, create bool) (deploymentInfo, error) {
	var root string
	var err error
	if rawRoot != "" {
		root, err = state.ResolveExplicitDataRoot(rawRoot)
	} else {
		root, err = state.ResolveDataRoot()
	}
	if err != nil {
		return deploymentInfo{}, err
	}
	value := deploymentInfo{Root: root}
	if create {
		if err := (state.Store{Root: root}).EnsureRoot(); err != nil {
			return deploymentInfo{}, err
		}
	}
	return value, nil
}

func deploymentLockPath(root string) string { return filepath.Join(root, "locks", "lock") }

// deploymentLockWait bounds how long a command queues behind another one.
var deploymentLockWait = 10 * time.Minute

// acquireDeploymentLock serializes every mutating barn invocation on the
// one global deployment. flock releases automatically on process exit.
func acquireDeploymentLock(ctx context.Context, root string, shared bool, progress activity.Reporter) (*lock.File, error) {
	held, err := waitForLock(ctx, deploymentLockPath(root), shared, progress)
	if err == nil && shared {
		if pendingErr := checkSnapshotPending(root); pendingErr != nil {
			return nil, lock.JoinRelease(pendingErr, held, "snapshot read lock")
		}
	}
	if err == nil && !shared {
		if err := beforeDeploymentWrite(ctx, root); err != nil {
			return nil, lock.JoinRelease(err, held, "deployment recovery lock")
		}
	}
	return held, err
}

// waitForLock takes a Barn lock. While another command holds it, progress
// names that command; after deploymentLockWait the wait ends in a conflict.
// An exclusive holder records itself for the next waiter.
func waitForLock(ctx context.Context, path string, shared bool, progress activity.Reporter) (*lock.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	held, err := lock.TryAcquire(path, shared)
	if errors.Is(err, lock.ErrBusy) {
		progress.Report(activity.Event{Phase: "lock", Message: "Waiting for another barn command: " + lockHolder(path)})
		waitCtx, cancel := context.WithTimeout(ctx, deploymentLockWait)
		defer cancel()
		held, err = lock.Acquire(waitCtx, path, shared)
		if err != nil && errors.Is(err, context.DeadlineExceeded) && !errors.Is(ctx.Err(), context.Canceled) {
			return nil, failure.New(failure.Conflict, fmt.Errorf("another barn command still holds the deployment: %s", lockHolder(path))).Because("deployment_busy").Then("retry when it finishes")
		}
	}
	if err != nil {
		return nil, err
	}
	if !shared {
		// The record only makes a waiter's message readable; never fail on it.
		_ = held.Record(currentHolder())
	}
	return held, nil
}

// tryDeploymentLock takes the deployment lock only if it is free. When it is
// busy it returns no lock and the holder: read-only commands then show the
// recorded state instead of queueing behind a long operation.
func tryDeploymentLock(root string, shared bool) (*lock.File, string, error) {
	path := deploymentLockPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, "", err
	}
	held, err := lock.TryAcquire(path, shared)
	if errors.Is(err, lock.ErrBusy) {
		return nil, lockHolder(path), nil
	}
	if err == nil && !shared {
		if err := beforeDeploymentWrite(context.Background(), root); err != nil {
			return nil, "", lock.JoinRelease(err, held, "deployment recovery lock")
		}
		_ = held.Record(currentHolder())
	}
	return held, "", err
}

type holderRecord struct {
	PID     int       `json:"pid"`
	Command string    `json:"command"`
	Started time.Time `json:"started"`
}

// maxHolderCommand keeps a long exec script from outgrowing the lock record.
const maxHolderCommand = 200

func currentHolder() []byte {
	command := strings.Join(append([]string{filepath.Base(os.Args[0])}, os.Args[1:]...), " ")
	if len(command) > maxHolderCommand {
		command = command[:maxHolderCommand] + "…"
	}
	data, _ := json.Marshal(holderRecord{PID: os.Getpid(), Command: command, Started: time.Now().UTC()})
	return data
}

// lockHolder describes the command holding path, e.g.
// "barn up (pid 4821, since 14:02:31)". A start time stays true however
// long the message is displayed; an elapsed time would not.
func lockHolder(path string) string {
	var holder holderRecord
	if err := json.Unmarshal(lock.Owner(path), &holder); err != nil || holder.PID <= 0 || holder.Command == "" {
		return "another barn command"
	}
	return fmt.Sprintf("%s (pid %d, since %s)", holder.Command, holder.PID, holder.Started.Local().Format("15:04:05"))
}

// acquireLock takes the deployment lock; the caller must Release it.
func acquireLock(ctx context.Context, deployment deploymentInfo, shared bool) (*lock.File, error) {
	return acquireDeploymentLock(ctx, deployment.Root, shared, nil)
}

// PurgeDeployment removes what destroy deliberately preserves: keys and the
// deployment state documents. Images stay cached; persistent disks must have
// been deleted already.
func (m Manager) PurgeDeployment(ctx context.Context) (returnErr error) {
	deploymentValue, err := m.openDeployment(false)
	if err != nil {
		return err
	}
	deploymentLock, err := acquireDeploymentLock(ctx, deploymentValue.Root, false, m.Progress)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = lock.JoinRelease(returnErr, deploymentLock, "deployment purge lock")
	}()
	return m.purgeDeploymentLocked(ctx, deploymentValue)
}

func (m Manager) purgeDeploymentLocked(ctx context.Context, deploymentValue deploymentInfo) error {
	if err := ensureNoRetainedNodes(ctx, deploymentValue); err != nil {
		return err
	}
	if _, err := snapshotInventory(deploymentValue.Root); err != nil {
		return err
	}
	if err := (snapshot.Store{Root: deploymentValue.Root}).Purge(); err != nil {
		return err
	}
	if _, err := m.purgeKeysLocked(ctx, deploymentValue, true); err != nil {
		return err
	}
	root := deploymentValue.Root
	for _, name := range []string{"state.json", "events.jsonl", "time-sync.json", "time-last.json"} {
		if err := os.Remove(filepath.Join(root, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	for _, directory := range []string{"nodes", "disks", "guest-warnings"} {
		if err := os.Remove(filepath.Join(root, directory)); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) {
			return err
		}
	}
	return nil
}

// verifyResidualPurgeRoot checks whether root exists and is a current-user
// real directory protected from group/world writes before a residual purge.
func verifyResidualPurgeRoot(root string) (exists bool, err error) {
	info, statErr := os.Lstat(root)
	if errors.Is(statErr, os.ErrNotExist) {
		return false, nil
	}
	if statErr != nil {
		return false, fmt.Errorf("inspect deployment root for purge: %w", statErr)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o022 != 0 || int(stat.Uid) != os.Geteuid() {
		return true, failure.New(failure.Integrity, fmt.Errorf("deployment root is not a current-user directory protected from group/world writes: %s", root))
	}
	return true, nil
}

// ResidualPurgeResult summarizes a state-less residual purge.
type ResidualPurgeResult struct {
	DeletedDisks int
	SSHConfig    sshconfig.Result
	SSHError     error
}

// InspectResidualPurge resolves and validates BARN_HOME before confirming a
// residual purge when state.json is absent.
func InspectResidualPurge() (root string, exists bool, err error) {
	root, err = state.ResolveDataRoot()
	if err != nil {
		return "", false, failure.New(failure.Integrity, err)
	}
	exists, err = verifyResidualPurgeRoot(root)
	return root, exists, err
}

// PurgeResidual deletes strictly inventoried persistent disks, allowlisted
// keys, residual deployment files, and the Barn SSH config fragment when
// deployment state.json is already absent. A single exclusive deployment lock
// spans the residual precondition recheck, disk deletion, key purge, and state
// file cleanup so a concurrent `barn up` cannot have its new state unlinked.
func (m Manager) PurgeResidual(ctx context.Context) (ResidualPurgeResult, error) {
	deletedCount, err := m.purgeResidualLocked(ctx)
	if err != nil {
		return ResidualPurgeResult{}, err
	}
	m.Progress.Report(activity.Event{Phase: "purge", Message: "Removing the SSH client configuration"})
	sshResult, sshErr := m.ReconcileSSHAfterRemoval(ctx, "barn", "", false)
	return ResidualPurgeResult{
		DeletedDisks: deletedCount,
		SSHConfig:    sshResult,
		SSHError:     sshErr,
	}, nil
}

func (m Manager) purgeResidualLocked(ctx context.Context) (_ int, returnErr error) {
	deploymentValue, err := m.openDeployment(false)
	if err != nil {
		return 0, failure.Fallback(failure.Integrity, fmt.Errorf("deployment state is missing; refuse unsafe residual purge: %w", err))
	}
	if _, err := verifyResidualPurgeRoot(deploymentValue.Root); err != nil {
		return 0, err
	}
	deploymentLock, err := m.acquireRemovalLock(ctx, deploymentValue.Root)
	if err != nil {
		return 0, failure.Fallback(failure.Integrity, fmt.Errorf("deployment state is missing; refuse unsafe residual purge: %w", err))
	}
	defer func() {
		returnErr = lock.JoinRelease(returnErr, deploymentLock, "residual purge lock")
	}()
	if _, err := verifyResidualPurgeRoot(deploymentValue.Root); err != nil {
		return 0, err
	}
	statePath := filepath.Join(deploymentValue.Root, "state.json")
	if _, statErr := os.Lstat(statePath); statErr == nil {
		return 0, failure.New(failure.Conflict, errors.New("deployment state appeared before residual purge; run barn destroy --purge instead")).Then("run barn destroy --purge")
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return 0, failure.Fallback(failure.Integrity, fmt.Errorf("inspect deployment state before residual purge: %w", statErr))
	}
	if _, err := snapshotInventory(deploymentValue.Root); err != nil {
		return 0, err
	}
	m.Progress.Report(activity.Event{Phase: "purge", Message: "Removing retained persistent disks"})
	deleted, err := m.deletePersistentLocked(ctx, deploymentValue)
	if err != nil {
		return 0, failure.Fallback(failure.Integrity, fmt.Errorf("deployment state is missing; refuse unsafe residual purge: %w", err))
	}
	m.Progress.Report(activity.Event{Phase: "purge", Message: "Removing deployment keys and state"})
	if err := m.purgeDeploymentLocked(ctx, deploymentValue); err != nil {
		return 0, fmt.Errorf("purge residual deployment data: %w", err)
	}
	return len(deleted), nil
}

func deploymentInUseForRoot(ctx context.Context, root string, labelRoot bool) error {
	store := state.Store{Root: root}
	names, err := store.ListNodes()
	if err != nil {
		if labelRoot {
			return fmt.Errorf("cannot inspect Barn deployment nodes in BARN_HOME=%s: %w", root, err)
		}
		return fmt.Errorf("cannot inspect Barn deployment nodes: %w", err)
	}
	nodesDir := filepath.Join(root, "nodes")
	audit := runtimeIdentityAuditor(time.Second)
	for _, name := range names {
		if name == ".DS_Store" {
			if dsErr := ownedRegularWithin(nodesDir, filepath.Join(nodesDir, name)); dsErr == nil {
				continue
			}
		}
		node, readErr := store.ReadNode(name)
		if readErr != nil {
			if labelRoot {
				return fmt.Errorf("cannot read node %s state in BARN_HOME=%s (%v); stop or repair that deployment before removing the network", name, root, readErr)
			}
			return fmt.Errorf("cannot read node %s state (%v); stop or repair the deployment before removing the network", name, readErr)
		}
		observation, auditErr := audit(ctx, node)
		if auditErr != nil {
			if labelRoot {
				return fmt.Errorf("node %s runtime audit in BARN_HOME=%s is inconclusive (%v); stop that deployment first", name, root, auditErr)
			}
			return fmt.Errorf("node %s runtime audit is inconclusive (%v); stop the deployment first", name, auditErr)
		}
		if observation.Live {
			if labelRoot {
				return fmt.Errorf("node %s is running in BARN_HOME=%s; inspect with barn ps and stop it first", node.Node, root)
			}
			return fmt.Errorf("node %s is running; stop the deployment first", node.Node)
		}
	}
	return nil
}

// DeploymentInUse refuses privileged network teardown while any recorded node
// of the single deployment is provably live, ambiguously live, or unreadable,
// or while the Barn data root cannot be resolved.
func DeploymentInUse(ctx context.Context) error {
	root, err := state.ResolveDataRoot()
	if err != nil {
		return fmt.Errorf("cannot verify whether a Barn deployment is active: %w", err)
	}
	return deploymentInUseForRoot(ctx, root, false)
}

// FilterRecordedAddresses drops addresses belonging to this deployment's own
// recorded nodes so preflight does not report a running lab as a conflict.
func FilterRecordedAddresses(addresses []string) []string {
	root, err := state.ResolveDataRoot()
	if err != nil {
		return addresses
	}
	deploymentState, err := (state.Store{Root: root}).ReadDeployment()
	if err != nil {
		return addresses
	}
	recorded := make(map[string]struct{}, len(deploymentState.Resolved.Nodes))
	for _, node := range deploymentState.Resolved.Nodes {
		recorded[node.Address] = struct{}{}
	}
	filtered := make([]string, 0, len(addresses))
	for _, address := range addresses {
		if _, mine := recorded[address]; !mine {
			filtered = append(filtered, address)
		}
	}
	return filtered
}

func validImageDigest(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 32 && value == fmt.Sprintf("%x", decoded)
}

// NodeImageReferences protects each node's backing filename as well as its
// recorded digest, including bases retired from the current catalog.
func NodeImageReferences(dataRoot string) ([]image.Entry, error) {
	references, err := snapshotReferences(dataRoot)
	if err != nil {
		return nil, err
	}
	store := state.Store{Root: dataRoot}
	names, readErr := store.ListNodes()
	if readErr != nil {
		return nil, readErr
	}
	for _, name := range names {
		if transaction, transactionErr := store.ReadTransaction(name); transactionErr == nil {
			return nil, fmt.Errorf("node %s has pending transaction %s", name, transaction.OperationID)
		} else if !errors.Is(transactionErr, os.ErrNotExist) {
			return nil, transactionErr
		}
		node, nodeErr := store.ReadNode(name)
		if nodeErr != nil {
			return nil, fmt.Errorf("read node %s before image prune: %w", name, nodeErr)
		}
		if !validImageDigest(node.Image.Digest) {
			return nil, fmt.Errorf("node %s has an invalid image digest", name)
		}
		arches := []string{invocationGuestArch(node.Invocation.Binary, node.Invocation.Args)}
		if arches[0] == "" {
			// Older invocations may not identify the guest architecture.
			arches = []string{"amd64", "arm64"}
		}
		for _, arch := range arches {
			file := image.CacheFile(node.Image.Alias, node.Image.Release, arch, node.Image.Digest)
			references = append(references, image.Entry{SHA256: node.Image.Digest, CacheFile: file})
		}
	}
	return references, nil
}

// CheckImageCacheInUse returns an image.CacheReferenceCheck that refuses to
// quarantine a damaged cache file while any deployment node has an unresolved
// transaction or still references the backing file by digest, alias/release, or
// qcow2 backing path.
func CheckImageCacheInUse(dataRoot string) image.CacheReferenceCheck {
	return func(ctx context.Context, entry image.Entry, cachePath string, inspect func(context.Context, string) (disk.Info, error)) error {
		refs, err := snapshotReferences(dataRoot)
		if err != nil {
			return err
		}
		for _, r := range refs {
			if r.SHA256 == entry.SHA256 || r.CacheFile == entry.CacheFile || filepath.Join(dataRoot, "images", r.CacheFile) == cachePath {
				return fmt.Errorf("cached image is still referenced by a snapshot")
			}
		}
		store := state.Store{Root: dataRoot}
		names, err := store.ListNodes()
		if err != nil {
			return err
		}
		for _, name := range names {
			if _, err := store.ReadTransaction(name); !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("cannot replace cached image while node %s has an unresolved transaction", name)
			}
			recorded, err := store.ReadNode(name)
			if err != nil {
				return fmt.Errorf("cannot establish image references for node %s: %w", name, err)
			}
			// Catalog metadata may have changed since an overlay was created. Match
			// the logical artifact as well as its digest before moving a backing file.
			if recorded.Image.Digest == entry.SHA256 || recorded.Image.Alias == entry.Alias && recorded.Image.Release == entry.Release {
				return fmt.Errorf("cached image is still referenced by node %s; its backing file was preserved", name)
			}
			path, err := rootDiskPath(dataRoot, recorded)
			if err != nil {
				return err
			}
			base, err := inspect(ctx, path)
			if err != nil {
				return fmt.Errorf("cannot establish backing file for node %s: %w", name, err)
			}
			if sameHomeFile(dataRoot, base.FullBackingFilename, cachePath) {
				return fmt.Errorf("cached image is still referenced by node %s; its backing file was preserved", name)
			}
		}
		return nil
	}
}

func (m Manager) localRemovalScope(root string) (*nukeScope, error) {
	paths := []string{".barn-home-id", "state.json", "nodes", "snapshots"}
	if len(m.Nodes) == 0 {
		paths = append(paths, "disks", "keys")
	}
	return captureRemovalScope(root, nil, m.Nodes, paths)
}

func removalScopeChanged() error {
	return failure.New(failure.Conflict, errors.New("deployment changed since the deletion preview; review the scope and retry")).Because("deployment_changed")
}

// PreviewRemoval binds a prompt to the applied spec and artifact identities.
// A nil spec denotes a residual purge. Never hold the lock during user input.
func (m *Manager) PreviewRemoval(ctx context.Context, expected *spec.Resolved) (returnErr error) {
	deployment, err := m.openDeployment(false)
	if err != nil {
		return err
	}
	held, err := acquireDeploymentLock(ctx, deployment.Root, true, m.Progress)
	if err != nil {
		return err
	}
	defer func() { returnErr = lock.JoinRelease(returnErr, held, "removal preview lock") }()
	current, err := (state.Store{Root: deployment.Root}).ReadDeployment()
	if expected == nil {
		if !errors.Is(err, os.ErrNotExist) {
			return removalScopeChanged()
		}
	} else {
		if err != nil {
			return err
		}
		hash, err := spec.Hash(*expected)
		if err != nil {
			return err
		}
		if hash != current.SpecHash {
			return removalScopeChanged()
		}
	}
	scope, err := m.localRemovalScope(deployment.Root)
	if err != nil {
		return err
	}
	all, err := snapshotInventory(deployment.Root)
	if err != nil {
		return err
	}
	for _, item := range all {
		scope.snapshots = append(scope.snapshots, item.Name)
	}
	m.confirmedScope = scope
	return nil
}

func (m Manager) acquireRemovalLock(ctx context.Context, root string) (*lock.File, error) {
	if m.confirmedScope == nil {
		return acquireDeploymentLock(ctx, root, false, m.Progress)
	}
	held, err := waitForLock(ctx, deploymentLockPath(root), false, m.Progress)
	if err != nil {
		return nil, err
	}
	current, err := m.localRemovalScope(root)
	if err == nil && !m.confirmedScope.matches(current) {
		err = removalScopeChanged()
	}
	if err == nil {
		err = beforeDeploymentWrite(ctx, root)
	}
	if err != nil {
		return nil, lock.JoinRelease(err, held, "removal lock")
	}
	return held, nil
}
