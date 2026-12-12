package linuxvm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/execx"
	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/lock"
	"github.com/pgsty/barn/internal/naming"
	"github.com/pgsty/barn/internal/persistent"
	"github.com/pgsty/barn/internal/process"
	"github.com/pgsty/barn/internal/qmp"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/vm"
)

// Compare only objects in the deletion scope. Guest writes to an open
// virtual disk or serial log do not change the identity of that object.
type scopeEntry struct {
	path          string
	device, inode uint64
	digest        string
}
type nukeScope struct {
	exists    bool
	entries   []scopeEntry
	processes []process.Identity
	snapshots []string
}

func (s *nukeScope) matches(other *nukeScope) bool {
	return slices.Equal(s.entries, other.entries) && slices.Equal(s.processes, other.processes)
}

func captureNukeScope(root string, live []OrphanedQEMU) (*nukeScope, error) {
	return captureRemovalScope(root, live, nil, []string{".barn-home-id", "state.json", "nodes", "disks", "keys", "snapshots", "guest-warnings", "events.jsonl", "time-sync.json", "time-last.json"})
}

func captureRemovalScope(root string, live []OrphanedQEMU, selected, paths []string) (*nukeScope, error) {
	s := &nukeScope{}
	for _, p := range live {
		s.processes = append(s.processes, p.Identity)
	}
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	s.exists = true
	add := func(path string, info os.FileInfo) error {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("cleanup target is a symlink: %s", path)
		}
		stat := info.Sys().(*syscall.Stat_t)
		if int(stat.Uid) != os.Geteuid() {
			return fmt.Errorf("cleanup target belongs to a different user: %s", path)
		}
		entry := scopeEntry{path: path, device: uint64(stat.Dev), inode: uint64(stat.Ino)}
		if info.Mode().IsRegular() && (strings.HasSuffix(path, ".json") || filepath.Base(path) == ".barn-home-id") {
			digest, _, err := fsutil.SHA256File(path, 8<<20)
			if err != nil {
				return err
			}
			entry.digest = digest
		}
		s.entries = append(s.entries, entry)
		return nil
	}
	if err := add(root, info); err != nil {
		return nil, err
	}
	for _, name := range paths {
		target := filepath.Join(root, name)
		err := filepath.WalkDir(target, func(path string, d fs.DirEntry, err error) error {
			if path == target && errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			// Walk the nodes directory itself to verify its identity and
			// reject symlinks before descending into only the selected slots.
			if name == "nodes" && len(selected) != 0 && filepath.Dir(path) == target && !slices.Contains(selected, d.Name()) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			return add(path, info)
		})
		if err != nil {
			return nil, err
		}
	}
	return s, nil
}

func currentHomeProcesses(root string, opts GlobalDiscoverOptions) ([]OrphanedQEMU, error) {
	uid := os.Geteuid()
	if opts.UIDSet {
		uid = opts.UID
	}
	procs := opts.Processes
	if !opts.ProcessesSet {
		var err error
		procs, err = process.ListUserProcesses(uid)
		if err != nil {
			return nil, err
		}
	}
	key := canonicalOrClean(root)
	var live []OrphanedQEMU
	for _, p := range procs {
		if proc, ok := parseBarnQEMUProcess(p, uid); ok && canonicalOrClean(proc.DataRoot) == key {
			live = append(live, proc)
		}
	}
	return live, nil
}

func nukeHome(ctx context.Context, home GlobalHomeStatus, opts GlobalNukeOptions) (outcome GlobalHomeNukeOutcome, stage string, returnErr error) {
	outcome.Root = home.Root
	conflict := failure.New(failure.Conflict, fmt.Errorf("cleanup scope changed in %s; review the scope again", home.Root))
	if home.scope == nil {
		return outcome, "scope", conflict
	}
	deployment := deploymentInfo{Root: home.Root}
	if home.scope.exists && !home.processOnly {
		exists, err := verifyResidualPurgeRoot(home.Root)
		if err != nil {
			return outcome, "scope", err
		}
		if !exists {
			return outcome, "scope", conflict
		}
		// Recovery itself may write state. Take the raw deployment lock and
		// validate the confirmed snapshot before performing any recovery.
		if info, err := os.Lstat(filepath.Join(home.Root, "locks")); err == nil {
			if !info.IsDir() || info.Mode().Perm()&0022 != 0 {
				return outcome, "lock", fmt.Errorf("unsafe lock directory in %s", home.Root)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return outcome, "lock", err
		}
		held, err := waitForLock(ctx, deploymentLockPath(home.Root), false, opts.Progress)
		if err != nil {
			return outcome, "lock", err
		}
		defer func() { returnErr = lock.JoinRelease(returnErr, held, "global cleanup lock") }()
	}
	live, err := currentHomeProcesses(home.Root, opts.GlobalDiscoverOptions)
	if err != nil {
		return outcome, "scope", err
	}
	current, err := captureNukeScope(home.Root, live)
	if err != nil {
		return outcome, "scope", err
	}
	if !home.scope.matches(current) {
		return outcome, "scope", conflict
	}
	if current.exists && !home.processOnly {
		if err := recoverSnapshots(ctx, home.Root); err != nil {
			return outcome, "snapshot", err
		}
		if _, err := snapshotInventory(home.Root); err != nil {
			return outcome, "snapshot", err
		}
	}
	stopOrphan := opts.StopOrphan
	if stopOrphan == nil {
		stopOrphan = defaultStopOrphan
	}
	for _, orphan := range home.orphans {
		opts.Progress.Report(activity.Event{Phase: "nuke", Node: orphan.Node, State: "stopping", Message: fmt.Sprintf("stopping orphaned VM (pid %d) in %s", orphan.Identity.PID, home.Root)})
		if err := stopOrphan(ctx, orphan); err != nil {
			return outcome, "orphan", err
		}
		outcome.ReapedOrphans++
	}
	if !current.exists || home.processOnly {
		outcome.Action = "reaped_orphans"
		return outcome, "", nil
	}
	manager := Manager{DataRoot: home.Root, BarnVersion: opts.BarnVersion, ImmediateStop: true, Parallelism: opts.Parallelism, Progress: opts.Progress}
	if _, err := os.Lstat(filepath.Join(home.Root, "state.json")); err == nil {
		if err := reconcileControlHashes(home.Root); err != nil {
			return outcome, "destroy", err
		}
		status, err := manager.destroyLocked(ctx, deployment, nil, true)
		if err != nil {
			return outcome, "destroy", err
		}
		outcome.DestroyedNodes = len(status.Nodes)
		outcome.Action = "purged"
	} else if errors.Is(err, os.ErrNotExist) {
		count, err := recoverResidualNodes(ctx, deployment, opts.Progress)
		outcome.DestroyedNodes = count
		if err != nil {
			return outcome, "residual", failure.Fallback(failure.Integrity, err)
		}
		outcome.Action = "purged_residual"
	} else {
		return outcome, "scope", err
	}
	disks, err := manager.deletePersistentLocked(ctx, deployment)
	if err != nil {
		return outcome, "persistent", failure.Fallback(failure.Integrity, err)
	}
	outcome.DeletedPersistentDisks = len(disks)
	if err := manager.purgeDeploymentLocked(ctx, deployment); err != nil {
		return outcome, "purge", err
	}
	if opts.Registry != nil && opts.Registry.Dir != "" {
		if err := opts.Registry.Remove(ctx, home.Root); err != nil {
			return outcome, "registry", err
		}
	}
	return outcome, "", nil
}

// A committed node contains its own UUID, invocation, process identity, disks
// and runtime paths. Use that record and the regular destroy allowlist when
// the deployment document is lost. Unknown node files remain for inspection.
func recoverResidualNodes(ctx context.Context, deployment deploymentInfo, progress activity.Reporter) (int, error) {
	store := state.Store{Root: deployment.Root}
	names, err := store.ListNodes()
	if err != nil {
		return 0, err
	}
	count := 0
	for _, name := range names {
		if name == ".DS_Store" {
			continue
		}
		dir, err := store.NodeDir(name)
		if err != nil {
			return count, err
		}
		node, err := store.ReadNode(name)
		if errors.Is(err, os.ErrNotExist) {
			if _, err := os.Lstat(filepath.Join(dir, "private-prepare.json")); err == nil {
				if _, err := rollbackPrepared(deployment, name, true); err != nil {
					return count, err
				}
				continue
			}
			return count, fmt.Errorf("will not remove node %s without a node record or prepare journal", name)
		}
		if err != nil {
			return count, err
		}
		if err := removeResidualNode(ctx, deployment, store, node, progress); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}
func removeResidualNode(ctx context.Context, deployment deploymentInfo, store state.Store, node state.NodeState, progress activity.Reporter) error {
	dir, err := store.NodeDir(node.Node)
	if err != nil {
		return err
	}
	runtime, ok := parseBarnQEMUProcess(process.LiveProcess{Argv: append([]string{node.Invocation.Binary}, node.Invocation.Args...)}, os.Geteuid())
	if !ok || runtime.Node != node.Node || runtime.VMUUID != node.VMUUID || canonicalOrClean(runtime.DataRoot) != canonicalOrClean(deployment.Root) || runtime.RuntimeDir != node.Runtime.Directory || runtime.QMP != node.Runtime.QMP || runtime.PIDFile != node.Runtime.PIDFile {
		return fmt.Errorf("node %s runtime identity differs from its invocation", node.Node)
	}
	if node.RootDisk != filepath.Join(dir, "root.qcow2") || node.Seed != filepath.Join(dir, "seed.iso") || node.NVRAM != "" && node.NVRAM != filepath.Join(dir, "nvram.fd") {
		return fmt.Errorf("node %s boot disk paths differ from its deployment", node.Node)
	}
	if err := finalizePrepared(deployment, node.Node); err != nil {
		return err
	}
	dir, files, err := privateNodeTargets(deployment, node)
	if err != nil {
		return err
	}
	var disks []persistent.Identity
	for _, disk := range node.DataDisks {
		if !disk.Persistent {
			if !naming.ValidNodeName(disk.Name) || disk.Path != filepath.Join(dir, disk.Name+".qcow2") {
				return fmt.Errorf("invalid path for node disk %s", disk.Name)
			}
			continue
		}
		serial, err := identity.DiskSerial(node.Node, disk.Name)
		if err != nil || !naming.ValidNodeName(disk.Name) || serial != disk.Serial {
			return fmt.Errorf("persistent disk %s/%s identity is invalid", node.Node, disk.Name)
		}
		local := filepath.Join(dir, disk.Name+".qcow2")
		retained := filepath.Join(deployment.Root, "disks", node.Node, disk.Name, "disk.qcow2")
		if disk.Path != local && disk.Path != retained {
			return fmt.Errorf("persistent disk %s is outside its recorded locations", disk.Name)
		}
		disks = append(disks, persistent.Identity{Node: node.Node, Name: disk.Name, Size: disk.Size, Serial: serial, Mount: disk.Mount, Filesystem: privateFilesystem(disk.RequestedFilesystem)})
	}
	obs, err := runtimeIdentityAuditor(time.Second)(ctx, node)
	if err != nil {
		return err
	}
	if obs.Live {
		runner := vm.Lifecycle{QMP: &qmp.Client{Timeout: 2 * time.Second}, Runner: execx.OSRunner{Timeout: 15 * time.Second}}
		if err := runner.StopImmediate(ctx, node.Runtime.QMP, node.Node, node.VMUUID, processIdentity(node.Process), node.Invocation); err != nil {
			return err
		}
	}
	if err := checkRuntimeUnused(node); err != nil {
		return err
	}
	report := func(name, phase, message string, done bool) {
		progress.Report(activity.Event{Phase: "nuke", Node: name, State: phase, Message: message, Done: done})
	}
	return deleteDestroyedNode(deployment, store, node, files, dir, disks, report)
}
