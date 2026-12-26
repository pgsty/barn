package linuxvm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/lock"
	"github.com/pgsty/barn/internal/openssh"
	"github.com/pgsty/barn/internal/persistent"
	"github.com/pgsty/barn/internal/process"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/sshkeys"
	"github.com/pgsty/barn/internal/state"
)

func ownedRegularWithin(root, path string) error {
	inside, err := fsutil.IsWithin(root, path)
	if err != nil || !inside {
		return fmt.Errorf("destroy target escapes node root: %s", path)
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("destroy target is unsafe: %s", path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("destroy target is not owned by the current user: %s", path)
	}
	return nil
}

func removeOwnedRegularWithin(root, path string) error {
	if err := ownedRegularWithin(root, path); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return fsutil.SyncDir(root)
}

func privateNodeTargets(deploymentValue deploymentInfo, node state.NodeState) (string, []string, error) {
	nodeDir, err := deploymentValue.NodeDir(node.Node)
	if err != nil {
		return "", nil, err
	}
	expected := map[string]struct{}{
		filepath.Join(nodeDir, "state.json"): {}, node.RootDisk: {}, node.Seed: {},
		filepath.Join(nodeDir, "serial.log"): {}, filepath.Join(nodeDir, "qemu.log"): {},
	}
	if node.NVRAM != "" {
		expected[node.NVRAM] = struct{}{}
	}
	for _, disk := range node.DataDisks {
		inside, err := fsutil.IsWithin(nodeDir, disk.Path)
		if err != nil {
			return "", nil, err
		}
		if inside {
			expected[disk.Path] = struct{}{}
		} else if !disk.Persistent {
			return "", nil, fmt.Errorf("non-persistent private disk escapes node root: %s", disk.Path)
		}
	}
	entries, err := os.ReadDir(nodeDir)
	if err != nil {
		return "", nil, err
	}
	for _, entry := range entries {
		path := filepath.Join(nodeDir, entry.Name())
		if entry.Name() == ".DS_Store" {
			if err := ownedRegularWithin(nodeDir, path); err != nil {
				return "", nil, err
			}
			expected[path] = struct{}{}
			continue
		}
		if _, ok := expected[path]; !ok {
			return "", nil, fmt.Errorf("will not destroy: unexpected file %s in the node directory", path)
		}
		if err := ownedRegularWithin(nodeDir, path); err != nil {
			return "", nil, err
		}
	}
	ordered := make([]string, 0, len(expected))
	if node.RootDisk != "" {
		ordered = append(ordered, node.RootDisk)
	}
	finderMetadata := filepath.Join(nodeDir, ".DS_Store")
	if _, err := os.Lstat(finderMetadata); err == nil {
		ordered = append(ordered, finderMetadata)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", nil, err
	}
	for _, disk := range node.DataDisks {
		if !disk.Persistent {
			ordered = append(ordered, disk.Path)
		}
	}
	for _, path := range []string{node.Seed, node.NVRAM, filepath.Join(nodeDir, "serial.log"), filepath.Join(nodeDir, "qemu.log"), filepath.Join(nodeDir, "state.json")} {
		if path != "" {
			ordered = append(ordered, path)
		}
	}
	return nodeDir, ordered, nil
}

func (m Manager) removeKnownHostEntries(ctx context.Context, deploymentValue deploymentInfo, nodes []state.NodeState) error {
	sshKeygen, err := m.lookPath("ssh-keygen")
	if err != nil {
		return err
	}
	aliases := make([]string, 0, len(nodes))
	for _, node := range nodes {
		aliases = append(aliases, openssh.HostKeyAlias(node.VMUUID))
	}
	return sshkeys.RemoveKnownHosts(ctx, m.runner(), sshKeygen, deploymentValue.Root, aliases)
}

func (m Manager) Destroy(ctx context.Context) (Status, error) {
	return m.destroy(ctx, destroyOptions{})
}

// DestroyWithDisks holds one deployment lock from the first stop through
// persistent disk deletion and optional key removal.
func (m Manager) DestroyWithDisks(ctx context.Context, purge bool) (Status, error) {
	if len(m.Nodes) != 0 {
		return Status{}, errors.New("persistent disk deletion requires the whole deployment")
	}
	return m.destroy(ctx, destroyOptions{deletePersistent: true, purge: purge})
}

type destroyTargets struct {
	nodes []state.NodeState
	files map[string][]string
	dirs  map[string]string
}

type destroyOptions struct {
	// check runs under the same exclusive lock as every stop and removal.
	check            func(deploymentInfo, state.DeploymentState) error
	deletePersistent bool
	purge            bool
}

func (m Manager) destroy(ctx context.Context, options destroyOptions) (_ Status, returnErr error) {
	deploymentValue, err := m.openDeployment(false)
	if err != nil {
		return Status{}, err
	}
	deploymentLock, err := m.acquireRemovalLock(ctx, deploymentValue.Root)
	if err != nil {
		return Status{}, err
	}
	defer func() {
		returnErr = lock.JoinRelease(returnErr, deploymentLock, "deployment destroy lock")
	}()
	status, err := m.destroyLocked(ctx, deploymentValue, options.check, options.purge)
	if err != nil || !options.deletePersistent {
		return status, err
	}
	report := func(phase, state, message string, done bool) {
		for _, node := range status.Nodes {
			m.Progress.Report(activity.Event{Phase: phase, State: state, Message: message, Done: done, Node: node.Name, Address: node.Address, CPUs: node.CPUs, Memory: node.Memory})
		}
	}
	report("destroy", "cleaning", "removing persistent data disks", false)
	deleted, err := m.deletePersistentLocked(ctx, deploymentValue)
	if err != nil {
		return status, fmt.Errorf("delete persistent disks: %w", err)
	}
	status.Message = fmt.Sprintf("destroyed node artifacts; explicitly deleted %d persistent data disk(s); image cache and keys preserved", len(deleted))
	if options.purge {
		report("purge", "cleaning", "removing deployment keys and state", false)
		if err := m.purgeDeploymentLocked(ctx, deploymentValue); err != nil {
			return status, fmt.Errorf("destroy succeeded but purge failed: %w", err)
		}
		status.Message = "destroyed node artifacts and persistent data disks; purged snapshots, deployment keys and state; images remain cached"
		report("purge", "purged", "node, disks, keys and state removed", true)
	} else {
		report("destroy", "removed", "node and persistent disks removed", true)
	}
	return status, nil
}

func (m Manager) destroyLocked(ctx context.Context, deploymentValue deploymentInfo, check func(deploymentInfo, state.DeploymentState) error, purge bool) (_ Status, returnErr error) {
	store := state.Store{Root: deploymentValue.Root}
	deploymentState, err := store.ReadDeployment()
	if err != nil {
		return Status{}, errors.New("the deployment has no valid state")
	}
	if check != nil {
		if err := check(deploymentValue, deploymentState); err != nil {
			return Status{}, err
		}
	}
	selected, err := selectedNodeNames(deploymentState.Resolved, m.Nodes)
	if err != nil {
		return Status{}, err
	}
	partial := len(selected) != len(deploymentState.Resolved.Nodes)
	if partial && !m.allowPartialDestroy {
		return Status{}, errors.New("destroy currently requires selecting the complete deployment")
	}
	selectedSet := nodeNameSet(selected)
	if purge {
		if _, err := snapshotInventory(deploymentValue.Root); err != nil {
			return Status{}, err
		}
	} else {
		affected := nodeNameSet(selected)
		if partial && m.dropFromSpec {
			if successor := controlSuccessor(deploymentState.Resolved, selectedSet); successor != "" {
				affected[successor] = struct{}{}
			}
		}
		if err := guardSnapshotNodes(deploymentValue.Root, affected); err != nil {
			return Status{}, err
		}
	}
	addresses := resolvedNodeAddresses(deploymentState.Resolved)
	reportNode := func(name, phase, message string, done bool) {
		m.Progress.Report(activity.Event{
			Phase: "destroy", Node: name, Address: addresses[name],
			State: phase, Message: message, Done: done,
		})
	}
	for _, name := range selected {
		reportNode(name, "queued", "waiting to remove node", false)
	}
	// Attribute node-specific errors without changing the deletion transaction.
	// Shared cleanup failures stay on the operation's summary and error line.
	activeNode := ""
	defer func() {
		if returnErr != nil && activeNode != "" {
			reportNode(activeNode, "failed", returnErr.Error(), true)
		}
	}()
	persistentIdentities, err := m.settleAndStopDestroyTargets(ctx, deploymentValue, store, deploymentState, selected, selectedSet, reportNode, &activeNode)
	if err != nil {
		return Status{}, err
	}
	collected, err := collectDestroyTargets(deploymentValue, store, selected, reportNode, &activeNode)
	if err != nil {
		return Status{}, err
	}
	// Destroying the control node elects a successor whose committed prepare
	// journal must be finished before its hash changes. Do that before any
	// node is marked or deleted, so a journal that cannot be finished refuses
	// the destroy instead of failing after the old control node is gone.
	successor := ""
	if partial && m.dropFromSpec {
		successor = controlSuccessor(deploymentState.Resolved, selectedSet)
	}
	if successor != "" {
		if _, err := store.ReadNode(successor); err == nil {
			if err := finalizePrepared(deploymentValue, successor); err != nil {
				return Status{}, fmt.Errorf("will not destroy the control node: its successor %s has an unfinished prepare record: %w", successor, err)
			}
		} else if !missingPath(err) {
			return Status{}, err
		}
	}
	deploymentStatePath := filepath.Join(deploymentValue.Root, "state.json")
	if !partial {
		if err := ownedRegularWithin(deploymentValue.Root, deploymentStatePath); err != nil {
			return Status{}, err
		}
	}
	for index := range collected.nodes {
		activeNode = collected.nodes[index].Node
		collected.nodes[index].Phase = state.Destroying
		collected.nodes[index].UpdatedAt = time.Now().UTC()
		if err := store.WriteNode(collected.nodes[index]); err != nil {
			return Status{}, err
		}
	}
	for _, node := range collected.nodes {
		activeNode = node.Node
		if err := deleteDestroyedNode(deploymentValue, store, node, collected.files[node.Node], collected.dirs[node.Node], persistentIdentities, reportNode); err != nil {
			return Status{}, err
		}
	}
	activeNode = ""
	return m.finishDestroyedDeployment(ctx, deploymentValue, store, deploymentState, collected.nodes, selected, selectedSet, partial, successor)
}

func (m Manager) settleAndStopDestroyTargets(ctx context.Context, deploymentValue deploymentInfo, store state.Store, deploymentState state.DeploymentState, selected []string, selectedSet map[string]struct{}, reportNode func(string, string, string, bool), activeNode *string) ([]persistent.Identity, error) {
	// An interrupted start, stop, or destroy leaves a transitional phase.
	// Settle it first (status proves the runtime dead, or live and ours), so
	// destroy can finish the job instead of sending the user elsewhere.
	interrupted := make([]string, 0)
	for _, name := range selected {
		if node, err := store.ReadNode(name); err == nil && (node.Phase == state.Starting || node.Phase == state.Stopping || node.Phase == state.Destroying) {
			interrupted = append(interrupted, name)
		}
	}
	if len(interrupted) != 0 {
		settling := m
		settling.Nodes = interrupted
		if _, err := settling.statusForLocked(ctx, deploymentValue, ""); err != nil {
			return nil, err
		}
	}
	needsStop := false
	stopNodes := make([]string, 0, len(selected))
	// All attached persistent disks share the inventory. Only selected nodes
	// need valid boot files, both before stopping and before removal.
	var allNodes []state.NodeState
	for _, definition := range deploymentState.Resolved.Nodes {
		_, include := selectedSet[definition.Name]
		*activeNode = ""
		if include {
			*activeNode = definition.Name
		}
		node, err := store.ReadNode(definition.Name)
		if missingPath(err) {
			// A node in the resolved spec without committed state is a pending
			// creation; there is nothing to stop or destroy for it.
			if include {
				reportNode(definition.Name, "removed", "node artifacts already absent", true)
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		allNodes = append(allNodes, node)
		if !include {
			continue
		}
		if _, err := nodeFilesAtRoot(deploymentValue.Root, node); err != nil {
			return nil, err
		}
		stopNodes = append(stopNodes, definition.Name)
		needsStop = needsStop || node.Phase == state.Running || node.Phase == state.Prepared || node.Phase == state.Starting || node.Phase == state.Stopping
	}
	*activeNode = ""
	identities, err := validatePrivatePersistentState(deploymentValue, deploymentState, allNodes)
	if err != nil {
		return nil, err
	}
	// Known-host cleanup runs after every artifact is gone; a missing tool
	// found only then would strand a half-destroyed deployment.
	if _, err := m.lookPath("ssh-keygen"); err != nil {
		return nil, failure.New(failure.Capability, fmt.Errorf("destroy needs ssh-keygen: %w", err))
	}
	if needsStop {
		stopper := m
		stopper.Nodes = stopNodes
		if _, err := stopper.stopLocked(ctx, deploymentValue); err != nil {
			return nil, err
		}
	}
	return identities, nil
}

func collectDestroyTargets(deploymentValue deploymentInfo, store state.Store, selected []string, reportNode func(string, string, string, bool), activeNode *string) (destroyTargets, error) {
	result := destroyTargets{
		nodes: make([]state.NodeState, 0, len(selected)),
		files: make(map[string][]string),
		dirs:  make(map[string]string),
	}
	for _, name := range selected {
		*activeNode = name
		node, err := store.ReadNode(name)
		if missingPath(err) {
			continue
		}
		if err != nil {
			return destroyTargets{}, err
		}
		node, err = nodeFilesAtRoot(deploymentValue.Root, node)
		if err != nil {
			return destroyTargets{}, err
		}
		reportNode(node.Node, "checking", "checking node files and runtime", false)
		if node.Phase != state.Stopped && node.Phase != state.Prepared && node.Phase != state.Destroying {
			return destroyTargets{}, interruptedPhaseError(node)
		}
		if process.MatchesLive(processIdentity(node.Process), node.Invocation) || process.Alive(node.Process.PID) {
			return destroyTargets{}, fmt.Errorf("will not destroy node %s while its QEMU process is running", node.Node)
		}
		if err := checkRuntimeUnused(node); err != nil {
			return destroyTargets{}, err
		}
		if err := finalizePrepared(deploymentValue, node.Node); err != nil {
			return destroyTargets{}, fmt.Errorf("finish committed prepare for %s: %w", node.Node, err)
		}
		nodeDir, nodeTargets, err := privateNodeTargets(deploymentValue, node)
		if err != nil {
			return destroyTargets{}, err
		}
		result.nodes = append(result.nodes, node)
		result.files[node.Node] = nodeTargets
		result.dirs[node.Node] = nodeDir
	}
	*activeNode = ""
	return result, nil
}

func deleteDestroyedNode(deploymentValue deploymentInfo, store state.Store, node state.NodeState, files []string, nodeDir string, persistentIdentities []persistent.Identity, reportNode func(string, string, string, bool)) error {
	reportNode(node.Node, "removing", "removing node files; keeping persistent disks", false)
	for _, identityValue := range persistentIdentities {
		if identityValue.Node != node.Node {
			continue
		}
		source := ""
		for _, dataDisk := range node.DataDisks {
			if dataDisk.Name == identityValue.Name {
				source = dataDisk.Path
				break
			}
		}
		if source == "" {
			return fmt.Errorf("persistent private disk %s/%s has no state path", identityValue.Node, identityValue.Name)
		}
		if _, err := persistent.Preserve(deploymentValue.Root, identityValue, source); err != nil {
			return err
		}
	}
	for _, path := range files {
		if err := removeOwnedRegularWithin(nodeDir, path); err != nil {
			return err
		}
	}
	if err := cleanupRuntime(node); err != nil {
		return err
	}
	if err := os.Remove(nodeDir); err != nil {
		return fmt.Errorf("node directory contains unexpected artifacts: %w", err)
	}
	// A stale diagnostic cache must not turn successful destruction into a
	// failure. Its instance identity also prevents reuse by a later VM.
	_ = store.WriteGuestWarnings(node, nil)
	reportNode(node.Node, "removed", "node removed; persistent disks kept", true)
	return nil
}

func (m Manager) finishDestroyedDeployment(ctx context.Context, deploymentValue deploymentInfo, store state.Store, deploymentState state.DeploymentState, nodes []state.NodeState, selected []string, selectedSet map[string]struct{}, partial bool, successor string) (Status, error) {
	m.report("destroy", "Removing known-host entries and updating deployment state")
	if err := m.removeKnownHostEntries(ctx, deploymentValue, nodes); err != nil {
		return Status{}, err
	}
	if !partial {
		if err := store.DeleteDeployment(); err != nil {
			return Status{}, err
		}
	}
	_ = pruneClockRecords(deploymentValue.Root, selected, !partial)
	elected := ""
	if partial && m.dropFromSpec {
		remaining := cloneResolved(deploymentState.Resolved)
		remaining.Nodes = remaining.Nodes[:0]
		for _, definition := range deploymentState.Resolved.Nodes {
			if _, removed := selectedSet[definition.Name]; !removed {
				remaining.Nodes = append(remaining.Nodes, definition)
			}
		}
		if successor != "" {
			remaining.Nodes[0].Control = true
			elected = successor
		}
		remainingHash, hashErr := spec.Hash(remaining)
		if hashErr != nil {
			return Status{}, hashErr
		}
		updated := state.DeploymentState{Schema: state.DeploymentSchema, BarnVersion: m.BarnVersion, SpecHash: remainingHash, Resolved: remaining, UpdatedAt: time.Now().UTC()}
		if err := writeElectedControl(store, updated); err != nil {
			return Status{}, err
		}
	}
	message := "destroyed node artifacts; image cache, keys, and persistent data disks preserved"
	switch {
	case partial && m.dropFromSpec && elected != "":
		message = fmt.Sprintf("destroyed and removed the selected node(s); %s is now the control node; peers, keys, and persistent data disks preserved", elected)
	case partial && m.dropFromSpec:
		message = "destroyed and removed the selected node(s); peers, keys, and persistent data disks preserved"
	case partial:
		message = "destroyed selected node artifacts for immediate recreate; deployment state, peer nodes, keys, and persistent data disks preserved"
	}
	result := Status{OperationID: m.OperationID, SpecHash: deploymentState.SpecHash, Message: message}
	if elected != "" {
		result.Note = fmt.Sprintf("%s is now the control node; update the inventory control role, then run barn up to install its control SSH access", elected)
	}
	for _, definition := range deploymentState.Resolved.Nodes {
		if _, include := selectedSet[definition.Name]; !include {
			continue
		}
		result.Nodes = append(result.Nodes, NodeStatus{Name: definition.Name, Address: definition.Address, State: state.Absent, Runtime: "inactive"})
	}
	return result, nil
}

// controlSuccessor names the node that becomes the control node when the
// selected nodes are removed: the first remaining node, if none of the
// remaining nodes is already the control node.
func controlSuccessor(resolved spec.Resolved, removed map[string]struct{}) string {
	first := ""
	for _, definition := range resolved.Nodes {
		if _, gone := removed[definition.Name]; gone {
			continue
		}
		if definition.Control {
			return ""
		}
		if first == "" {
			first = definition.Name
		}
	}
	return first
}

// writeElectedControl publishes the remaining deployment first. It is the
// commit record for the role change; a later exclusive operation can finish
// the node hash update if this process exits between the two writes. The
// successor's prepare journal was finished before anything was destroyed.
func writeElectedControl(store state.Store, updated state.DeploymentState) error {
	if err := store.WriteDeployment(updated); err != nil {
		return err
	}
	return reconcileControlHashes(store.Root)
}

// DestroyNodes destroys only the selected nodes and removes them from the
// deployment's resolved state and lock, so a later `up` does not resurrect
// them. This is the explicit removal path required by scale-in edits.
func (m Manager) DestroyNodes(ctx context.Context) (Status, error) {
	if len(m.Nodes) == 0 {
		return Status{}, errors.New("node destroy requires explicit node selectors")
	}
	m.allowPartialDestroy = true
	m.dropFromSpec = true
	return m.Destroy(ctx)
}

func (m Manager) Recreate(ctx context.Context) (Status, error) {
	deploymentValue, err := m.openDeployment(false)
	if err != nil {
		return Status{}, err
	}
	deploymentState, err := (state.Store{Root: deploymentValue.Root}).ReadDeployment()
	if err != nil {
		return Status{}, errors.New("the deployment has no valid state")
	}
	return m.RecreateResolved(ctx, deploymentState.Resolved)
}

func validatePrivateRecreatePersistent(deploymentValue deploymentInfo, current, requested spec.Resolved) error {
	currentIdentities, err := privatePersistentIdentities(deploymentValue, current)
	if err != nil {
		return err
	}
	requestedIdentities, err := privatePersistentIdentities(deploymentValue, requested)
	if err != nil {
		return err
	}
	wanted := make(map[string]persistent.Identity, len(requestedIdentities))
	for _, identityValue := range requestedIdentities {
		wanted[identityValue.Node+"\x00"+identityValue.Name] = identityValue
	}
	active, err := activePersistentDiskKeys(deploymentValue, current)
	if err != nil {
		return err
	}
	for _, identityValue := range currentIdentities {
		candidate, ok := wanted[identityValue.Node+"\x00"+identityValue.Name]
		// "auto" keeps whatever the retained disk was formatted with, so it is
		// compatible with any concrete filesystem on the other side.
		sameFilesystem := candidate.Filesystem == identityValue.Filesystem || candidate.Filesystem == "auto" || identityValue.Filesystem == "auto"
		if !ok {
			if _, exists := active[identityValue.Node+"\x00"+identityValue.Name]; exists {
				return fmt.Errorf("recreate desired configuration removes active persistent disk %s/%s; remove it with full-deployment `barn destroy --force --delete-persistent` or `barn purge` before recreate", identityValue.Node, identityValue.Name)
			}
			continue
		}
		if candidate.Serial != identityValue.Serial || candidate.Size != identityValue.Size || candidate.Mount != identityValue.Mount || !sameFilesystem {
			return fmt.Errorf("recreate desired configuration is incompatible with persistent disk %s/%s", identityValue.Node, identityValue.Name)
		}
	}
	validated, err := privatePersistentDesiredIdentities(deploymentValue, requested)
	if err != nil {
		return err
	}
	_, err = persistent.ValidateDesired(deploymentValue.Root, validated)
	return err
}

// recreateScope applies the node selection and refuses any stateful node the
// desired configuration omits. A whole-deployment recreate destroys every
// applied node and recreates only the desired ones, so an omitted node would
// otherwise be deleted without being named or recreated. Absence from the
// inventory never destroys; a node whose state cannot be read counts as
// stateful so an unreadable record is never deleted by omission.
func recreateScope(root string, current spec.Resolved, requested spec.Resolved, selectors []string) (spec.Resolved, error) {
	requested, err := applyNodeSelection(current, requested, selectors)
	if err != nil {
		return spec.Resolved{}, err
	}
	store := state.Store{Root: root}
	hasState := func(name string) bool {
		_, readErr := store.ReadNode(name)
		return !errors.Is(readErr, os.ErrNotExist)
	}
	if removed := diffResolved(current, requested, hasState).Removed; len(removed) != 0 {
		return spec.Resolved{}, failure.WithNext(fmt.Errorf("%w: %s; recreate would delete them without recreating them, and Barn never destroys a node because it left the inventory", ErrNodesRemoved, strings.Join(removed, ", ")), "barn destroy "+strings.Join(removed, " ")+", or add them back to the inventory")
	}
	return requested, nil
}

func (m Manager) recreateDeployment() (deploymentInfo, state.DeploymentState, error) {
	deploymentValue, err := m.openDeployment(false)
	if err != nil {
		return deploymentInfo{}, state.DeploymentState{}, err
	}
	deploymentState, err := (state.Store{Root: deploymentValue.Root}).ReadDeployment()
	if err != nil {
		return deploymentInfo{}, state.DeploymentState{}, errors.New("the deployment has no valid state")
	}
	return deploymentValue, deploymentState, nil
}

// RecreateTargets names the applied nodes a recreate destroys and replaces. It
// applies the same scope checks as RecreateResolved, so a confirmation prompt
// never lists less than the operation would delete.
func (m Manager) RecreateTargets(requested spec.Resolved) ([]string, error) {
	if err := validateResolved(requested); err != nil {
		return nil, err
	}
	deploymentValue, deploymentState, err := m.recreateDeployment()
	if err != nil {
		return nil, err
	}
	if _, err := recreateScope(deploymentValue.Root, deploymentState.Resolved, requested, m.Nodes); err != nil {
		return nil, err
	}
	return selectedNodeNames(deploymentState.Resolved, m.Nodes)
}

// RecreateResolved validates the complete desired private spec and persistent
// attachment contract before the first stop/destroy mutation.
func (m Manager) RecreateResolved(ctx context.Context, requested spec.Resolved) (Status, error) {
	if err := validateResolved(requested); err != nil {
		return Status{}, err
	}
	deploymentValue, deploymentState, err := m.recreateDeployment()
	if err != nil {
		return Status{}, err
	}
	requested, err = recreateScope(deploymentValue.Root, deploymentState.Resolved, requested, m.Nodes)
	if err != nil {
		return Status{}, err
	}
	if err := validatePrivateRecreatePersistent(deploymentValue, deploymentState.Resolved, requested); err != nil {
		return Status{}, err
	}
	selected, err := selectedNodeNames(deploymentState.Resolved, m.Nodes)
	if err != nil {
		return Status{}, err
	}
	requestedSelection, err := selectedNodeNames(requested, m.Nodes)
	if err != nil {
		return Status{}, err
	}
	runtimeRequested, err := selectedOperationResolved(state.Store{Root: deploymentValue.Root}, requested, requestedSelection, len(m.Nodes) != 0)
	if err != nil {
		return Status{}, err
	}
	boot, err := m.preflightBoot(ctx, runtimeRequested, requestedSelection)
	if err != nil {
		return Status{}, err
	}
	if err := m.ensureSSHAddressesUnused(nodesWithoutCommittedStateForRoot(deploymentValue.Root, resolvedNodeSelection(runtimeRequested, requestedSelection).Nodes)); err != nil {
		return Status{}, err
	}
	destroyManager := m
	if err := m.preflightShares(ctx, deploymentValue, state.Store{Root: deploymentValue.Root}, deploymentState.Resolved, requested, requestedSelection); err != nil {
		return Status{}, err
	}
	if len(selected) != len(deploymentState.Resolved.Nodes) {
		destroyManager.allowPartialDestroy = true
	}
	check := func(latestDeployment deploymentInfo, latest state.DeploymentState) error {
		if latest.SpecHash != deploymentState.SpecHash {
			return failure.New(failure.Conflict, errors.New("deployment changed while preparing recreate")).Because("deployment_changed").Then("review the inventory and retry recreate")
		}
		// A pending node can become committed without changing the deployment
		// hash. Recheck omissions and persistent disks after taking the lock.
		if _, err := recreateScope(latestDeployment.Root, latest.Resolved, requested, m.Nodes); err != nil {
			return err
		}
		if err := validatePrivateRecreatePersistent(latestDeployment, latest.Resolved, requested); err != nil {
			return err
		}
		return boot.checkReplacementInvocations(latestDeployment, requested, requestedSelection)
	}
	if _, err := destroyManager.destroy(ctx, destroyOptions{check: check}); err != nil {
		return Status{}, err
	}
	return m.Up(ctx, requested)
}
