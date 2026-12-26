package linuxvm

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/disk"
	"github.com/pgsty/barn/internal/lock"
	"github.com/pgsty/barn/internal/platform"
	"github.com/pgsty/barn/internal/qmp"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/vm"
)

// Reload is the stop/boot cycle that re-reads the desired inventory. The
// drift that up would refuse is refused here before any node stops, so a
// configuration that needs recreate or destroy never takes a healthy lab down.
func (m Manager) Reload(ctx context.Context, requested spec.Resolved) (Status, error) {
	if err := validateResolved(requested); err != nil {
		return Status{}, err
	}
	deploymentValue, err := m.openDeployment(false)
	if err != nil {
		return Status{}, err
	}
	store := state.Store{Root: deploymentValue.Root}
	persisted, err := store.ReadDeployment()
	if err != nil {
		return Status{}, errors.New("the deployment has no valid state")
	}
	requested, err = applyNodeSelection(persisted.Resolved, requested, m.Nodes)
	if err != nil {
		return Status{}, err
	}
	selected, err := selectedNodeNames(requested, m.Nodes)
	if err != nil {
		return Status{}, err
	}
	requested = preserveCommittedDefinitions(store, persisted.Resolved, requested)
	if err := guardSnapshotCreate(store.Root, requested, nil); err != nil {
		return Status{}, err
	}
	runtimeRequested, err := selectedOperationResolved(store, requested, selected, len(m.Nodes) != 0)
	if err != nil {
		return Status{}, err
	}
	hasState := func(name string) bool {
		_, readErr := store.ReadNode(name)
		return readErr == nil
	}
	if err := refuseDrift(diffResolved(persisted.Resolved, requested, hasState)); err != nil {
		return Status{}, err
	}
	creating := make([]string, 0)
	for _, name := range selected {
		if !hasState(name) {
			creating = append(creating, name)
		}
	}
	boot, err := m.preflightBoot(ctx, runtimeRequested, creating)
	if err != nil {
		return Status{}, err
	}
	if err := checkUpRuntime(store, resolvedNodeSelection(requested, selected), boot.Profile); err != nil {
		return Status{}, err
	}
	if err := m.preflightShares(ctx, deploymentValue, store, persisted.Resolved, requested, selected); err != nil {
		return Status{}, err
	}
	if err := validatePrivatePersistentDesired(deploymentValue, requested); err != nil {
		return Status{}, err
	}
	if err := m.ensureSSHAddressesUnused(m.nodesWithoutCommittedState(resolvedNodeSelection(requested, selected).Nodes)); err != nil {
		return Status{}, err
	}
	// Only nodes the deployment already records can stop; a selected node
	// that exists solely in the desired inventory is created on the way up.
	stopper := m
	stopper.Nodes = make([]string, 0, len(selected))
	for _, name := range selected {
		if hasState(name) {
			stopper.Nodes = append(stopper.Nodes, name)
		}
	}
	if len(stopper.Nodes) != 0 {
		if _, err := stopper.stop(ctx, deploymentValue.Root); err != nil {
			return Status{}, err
		}
	}
	m.DataRoot = deploymentValue.Root
	return m.upWithBackend(ctx, requested, &boot.Backend)
}

type existingUpPlan struct {
	deployment               *deploymentInfo
	requested                spec.Resolved
	runtimeRequested         spec.Resolved
	createNodes              []string
	expectedHash             string
	aliases                  []string
	startExistingAfterCreate bool
	startedExisting          *Status
}

func checkUpRuntime(store state.Store, selected spec.Resolved, profile platform.Profile) error {
	drifted, err := runtimeDriftNodes(store, selected, profile)
	if err != nil {
		return err
	}
	if len(drifted) != 0 {
		return fmt.Errorf("%w: existing node runtime differs for %s", ErrRecreateRequired, strings.Join(drifted, ", "))
	}
	return nil
}

func (m Manager) inspectExistingForUp(ctx context.Context, requested spec.Resolved, selected []string, hostProfile platform.Profile, backend networkBackend) (existingUpPlan, error) {
	plan := existingUpPlan{requested: requested, runtimeRequested: requested}
	existing, openErr := m.openDeployment(false)
	if openErr != nil {
		if !missingPath(openErr) {
			return existingUpPlan{}, openErr
		}
		plan.createNodes = append([]string(nil), selected...)
		if len(m.Nodes) != 0 {
			plan.runtimeRequested = resolvedNodeSelection(requested, selected)
		}
		return plan, nil
	}
	store := state.Store{Root: existing.Root}
	persisted, err := store.ReadDeployment()
	if missingPath(err) {
		plan.deployment = &existing
		plan.createNodes = append([]string(nil), selected...)
		if len(m.Nodes) != 0 {
			plan.runtimeRequested = resolvedNodeSelection(requested, selected)
		}
		return plan, nil
	}
	if err != nil {
		return existingUpPlan{}, err
	}
	plan.expectedHash = persisted.SpecHash
	requested, err = applyNodeSelection(persisted.Resolved, requested, m.Nodes)
	if err != nil {
		return existingUpPlan{}, err
	}
	requested = preserveCommittedDefinitions(store, persisted.Resolved, requested)
	runtimeRequested, err := selectedOperationResolved(store, requested, selected, len(m.Nodes) != 0)
	if err != nil {
		return existingUpPlan{}, err
	}
	hasState := func(name string) bool {
		_, readErr := store.ReadNode(name)
		return readErr == nil
	}
	diff := diffResolved(persisted.Resolved, requested, hasState)
	if err := refuseDrift(diff); err != nil {
		return existingUpPlan{}, err
	}
	plan.aliases = diff.Aliases
	selectedSet := nodeNameSet(selected)
	allRunning, allRunnable := true, true
	for _, definition := range requested.Nodes {
		if _, include := selectedSet[definition.Name]; !include {
			continue
		}
		node, err := store.ReadNode(definition.Name)
		if missingPath(err) {
			plan.createNodes = append(plan.createNodes, definition.Name)
			allRunning = false
			continue
		}
		if err != nil {
			return existingUpPlan{}, err
		}
		plan.startExistingAfterCreate = true
		if node.Phase != state.Running && node.Phase != state.Stopped && node.Phase != state.Prepared {
			recovering := m
			recovering.Nodes = []string{node.Node}
			if _, err := recovering.statusFor(ctx, existing, ""); err != nil {
				return existingUpPlan{}, err
			}
			node, err = store.ReadNode(definition.Name)
			if err != nil {
				return existingUpPlan{}, err
			}
			if node.Phase != state.Running && node.Phase != state.Stopped && node.Phase != state.Prepared {
				return existingUpPlan{}, interruptedPhaseError(node)
			}
		}
		allRunning = allRunning && node.Phase == state.Running
		allRunnable = allRunnable && (node.Phase == state.Running || node.Phase == state.Stopped || node.Phase == state.Prepared)
	}
	plan.requested = requested
	plan.runtimeRequested = runtimeRequested
	if len(plan.createNodes) != 0 {
		plan.deployment = &existing
		return plan, nil
	}
	if allRunning || allRunnable {
		var expected string
		if len(diff.Aliases) > 0 {
			runtime, err := selectRuntime(hostProfile, runtimeRequested)
			if err != nil {
				return existingUpPlan{}, err
			}
			if err := checkUpRuntime(store, resolvedNodeSelection(requested, selected), runtime.Profile); err != nil {
				return existingUpPlan{}, err
			}
			expected = persisted.SpecHash
			hash, err := spec.Hash(requested)
			if err != nil {
				return existingUpPlan{}, err
			}
			persisted = desiredDeploymentState(requested, hash, cmp.Or(m.BarnVersion, persisted.BarnVersion), time.Now().UTC())
		}
		// A partial start returns the per-node status together with its error.
		status, err := m.startExistingWithBackend(ctx, existing, persisted, hostProfile, &backend, expected)
		if status.SpecHash == persisted.SpecHash {
			status.UpdatedAliases = plan.aliases
		}
		plan.startedExisting = &status
		return plan, err
	}
	return plan, nil
}

func (m Manager) Up(ctx context.Context, requested spec.Resolved) (Status, error) {
	return m.upWithBackend(ctx, requested, nil)
}

func (m Manager) upWithBackend(ctx context.Context, requested spec.Resolved, preflighted *networkBackend) (_ Status, returnErr error) {
	m.retryGuestSetup = true
	if err := validateResolved(requested); err != nil {
		return Status{}, err
	}
	selected, err := selectedNodeNames(requested, m.Nodes)
	if err != nil {
		return Status{}, err
	}
	selectedRequested := resolvedNodeSelection(requested, selected)
	for _, node := range selectedRequested.Nodes {
		m.Progress.Report(activity.Event{
			Phase: "guest-ready", Node: node.Name, Address: node.Address, State: "queued",
			Message: "waiting for host preparation",
		})
	}
	hostProfile, err := m.nativeProfile()
	if err != nil {
		return Status{}, err
	}
	var backend networkBackend
	if preflighted != nil {
		backend = *preflighted
	} else {
		m.report("preflight", "Checking the fixed-IP network and QEMU capabilities")
		backend, err = m.preflight(ctx, hostProfile, selectedRequested)
		if err != nil {
			return Status{}, err
		}
		m.Progress.Report(activity.Event{Phase: "preflight", Message: "Network and QEMU preflight passed", Done: true})
	}

	upPlan, err := m.inspectExistingForUp(ctx, requested, selected, hostProfile, backend)
	if upPlan.startedExisting != nil {
		return *upPlan.startedExisting, err
	}
	if err != nil {
		return Status{}, err
	}
	requested = upPlan.requested
	createNodes := upPlan.createNodes

	if err := m.ensureSSHAddressesUnused(m.nodesWithoutCommittedState(selectedRequested.Nodes)); err != nil {
		return Status{}, err
	}
	runtime, err := selectRuntime(hostProfile, upPlan.runtimeRequested)
	if err != nil {
		return Status{}, err
	}
	if upPlan.expectedHash != "" && upPlan.deployment != nil {
		if err := checkUpRuntime(state.Store{Root: upPlan.deployment.Root}, resolvedNodeSelection(requested, selected), runtime.Profile); err != nil {
			return Status{}, err
		}
	}
	if runtime.Profile.Emulated {
		m.report("runtime", fmt.Sprintf("Using TCG compatibility mode for %s: %s; functional results are valid, performance results are not", runtime.Profile.Arch, runtime.Reason))
	}
	qemuPath, backend, err := m.resolveRuntimeQEMU(ctx, runtime.Profile, backend)
	if err != nil {
		return Status{}, err
	}
	if err := m.checkBootDevices(ctx, qemuPath, selectedHasShares(requested, selected)); err != nil {
		return Status{}, err
	}
	_, boot, err := m.resolveBootImages(ctx, runtime.Profile, upPlan.runtimeRequested, createNodes)
	if err != nil {
		return Status{}, err
	}
	m.report("image-resolve", fmt.Sprintf("Resolving images for %d node(s)", len(createNodes)))
	bases, _, err := m.resolveBases(ctx, runtime.Profile, resolvedNodeSelection(requested, createNodes))
	if err != nil {
		return Status{}, err
	}
	qemuImg, err := m.lookPath("qemu-img")
	if err != nil {
		return Status{}, err
	}
	sshPath, err := m.lookPath("ssh")
	if err != nil {
		return Status{}, err
	}
	deploymentValue := deploymentInfo{}
	if upPlan.deployment != nil {
		deploymentValue = *upPlan.deployment
	} else {
		deploymentValue, err = m.openDeployment(true)
		if err != nil {
			return Status{}, err
		}
	}
	if err := validatePrivatePersistentDesired(deploymentValue, requested); err != nil {
		return Status{}, err
	}
	allocator, err := waitForLock(ctx, state.AllocatorLockPath(deploymentValue.Root), false, m.Progress)
	if err != nil {
		return Status{}, err
	}
	defer func() {
		returnErr = lock.JoinRelease(returnErr, allocator, "deployment allocator lock")
	}()
	resolved := cloneResolved(requested)
	// An explicit recreate can use applied state as its inventory. The new
	// VM starts with today's aliases, independently of the superseded VM.
	creating := nodeNameSet(createNodes)
	for i, node := range resolved.Nodes {
		if _, fresh := creating[node.Name]; fresh {
			resolved.Nodes[i].IdentityAliases = nil
		}
	}
	sshPorts, err := allocateMissingSSHPorts(resolved, createNodes, make(map[uint16]struct{}), state.Store{Root: deploymentValue.Root})
	if err != nil {
		return Status{}, err
	}
	specHash, err := spec.Hash(resolved)
	if err != nil {
		return Status{}, err
	}
	nodeHashes, err := spec.NodeHashes(resolved)
	if err != nil {
		return Status{}, err
	}
	privateKeyPath, knownHosts, publicKey, err := m.ensureKeys(ctx, deploymentValue)
	if err != nil {
		return Status{}, err
	}
	privateKey, err := os.ReadFile(privateKeyPath)
	if err != nil {
		return Status{}, err
	}
	knownUUIDs := make(map[string]string)
	if upPlan.expectedHash != "" {
		knownUUIDs, err = committedNodeUUIDs(state.Store{Root: deploymentValue.Root}, resolved, createNodes)
		if err != nil {
			return Status{}, err
		}
	}
	plan, err := buildPlanForRoot(deploymentValue.Root, resolved, os.Getuid(), knownUUIDs, nil)
	if err != nil {
		return Status{}, err
	}
	generations := make(map[string]uint64, len(resolved.Nodes))
	for _, node := range resolved.Nodes {
		generations[node.Name] = 1
	}
	seedInput := seedData{PublicKey: publicKey, PrivateKey: string(privateKey), SpecHashes: nodeHashes, Generation: generations}
	if _, _, err := validateSeedInput(resolved, plan, seedInput); err != nil {
		return Status{}, err
	}
	firmware, err := m.firmwareForBoot(runtime.Profile, boot)
	if err != nil {
		return Status{}, err
	}
	prepare := prepareOptions{
		DeploymentRoot: deploymentValue.Root, Resolved: resolved, SpecHash: specHash, NodeHashes: nodeHashes, Plan: plan, SeedInput: &seedInput, Bases: bases, SSHPorts: sshPorts,
		Profile: runtime.Profile, QEMUBinary: qemuPath, Firmware: firmware, UseUEFI: boot == "uefi", Backend: backend,
		Disks: disk.Manager{QEMUImg: qemuImg, Runner: m.runner()},
	}
	lifecycle := nativeLifecycle{RetryGuestSetup: m.retryGuestSetup, Resolved: resolved, VM: vm.Lifecycle{Runner: m.runner(), QMP: &qmp.Client{Timeout: 5 * time.Second}, SSHUser: resolved.SSHUser}, Deployment: deploymentValue, Shares: shareSourcesByNode(resolved), SSHPath: sshPath, PrivateKey: privateKeyPath, KnownHosts: knownHosts, DarwinSocket: backend.DarwinSocket}
	readyTimeout, err := m.readyTimeout(resolved)
	if err != nil {
		return Status{}, err
	}
	startNodes := selected
	if len(createNodes) != 0 {
		startNodes = append([]string(nil), createNodes...)
	}
	controller := vmController{Deployment: deploymentValue, ExpectedHash: upPlan.expectedHash, Prepare: prepare, Lifecycle: &lifecycle, Concurrency: m.concurrency(len(resolved.Nodes)), ReadyTimeout: readyTimeout, NoWait: m.NoWait, CreateNodes: createNodes, StartNodes: startNodes, Version: m.BarnVersion, Progress: m.Progress}
	createResult, err := controller.CreateAndStart(ctx)
	if err != nil && m.RollbackFailed {
		err = rollbackCreateFailure(deploymentValue, createResult, err)
	}
	// A node-scoped prepare/start failure does not invalidate committed peers.
	// Only continue after the controller released its lock cleanly, and never
	// replay newly started nodes or continue through cancellation/global errors.
	if partial, partialCreate := err.(*PartialError); upPlan.startExistingAfterCreate && ctx.Err() == nil && (err == nil || partialCreate) {
		status, err := m.convergeExistingPeers(ctx, deploymentValue, hostProfile, backend, selected, createNodes, createResult, partial, err)
		if status.SpecHash == specHash {
			status.UpdatedAliases = upPlan.aliases
		}
		return status, err
	}
	if err != nil {
		status, statusErr := m.statusFor(ctx, deploymentValue, "")
		return statusWithReadiness(status, createResult.Start), errors.Join(err, statusErr)
	}
	if len(createNodes) != 0 {
		status, err := m.statusFor(ctx, deploymentValue, fmt.Sprintf("created and started %d node(s)", len(createNodes)))
		return statusWithReadiness(status, createResult.Start), err
	}
	status, err := m.statusFor(ctx, deploymentValue, "created and started the deployment")
	return statusWithReadiness(status, createResult.Start), err
}

func (m Manager) convergeExistingPeers(ctx context.Context, deploymentValue deploymentInfo, hostProfile platform.Profile, backend networkBackend, selected, createNodes []string, createResult createOutcome, partial *PartialError, createErr error) (Status, error) {
	deploymentState, readErr := (state.Store{Root: deploymentValue.Root}).ReadDeployment()
	if readErr != nil {
		return Status{}, errors.Join(createErr, readErr)
	}
	peers := m
	peers.Nodes = nil
	creating := nodeNameSet(createNodes)
	for _, name := range selected {
		if _, isNew := creating[name]; !isNew {
			peers.Nodes = append(peers.Nodes, name)
		}
	}
	peerStatus, peerErr := peers.startExistingWithBackend(ctx, deploymentValue, deploymentState, hostProfile, &backend, "")
	var err error
	switch {
	case partial != nil:
		if peerPartial := IsolatedPartial(peerErr); peerPartial != nil {
			combined := newPartialError(append(append([]NodeFailure(nil), partial.Failures...), peerPartial.Failures...), len(selected))
			combined.RolledBack = partial.RolledBack
			err = combined
		} else if peerErr == nil {
			combined := newPartialError(partial.Failures, len(selected))
			combined.RolledBack = partial.RolledBack
			err = combined
		} else {
			err = errors.Join(createErr, peerErr)
		}
	case IsolatedPartial(peerErr) != nil:
		// Count every selected node, not only the existing peers.
		err = newPartialError(IsolatedPartial(peerErr).Failures, len(selected))
	default:
		err = peerErr
	}
	status, statusErr := m.statusFor(ctx, deploymentValue, "")
	outcomes := append([]startOutcome(nil), createResult.Start...)
	for _, node := range peerStatus.Nodes {
		outcomes = append(outcomes, startOutcome{Node: node.Name, Ready: node.Ready, Error: node.Error, Warnings: node.Warnings, Repairs: node.Repairs})
	}
	if err == nil && statusErr == nil {
		status.Message = fmt.Sprintf("converged the deployment: created %d node(s) and started selected existing nodes", len(createResult.Commit.Nodes))
	}
	return statusWithReadiness(status, outcomes), errors.Join(err, statusErr)
}
