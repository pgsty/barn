package linuxvm

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/lock"
	"github.com/pgsty/barn/internal/platform"
	"github.com/pgsty/barn/internal/qmp"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/sshkeys"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/vm"
)

func (m Manager) startExisting(ctx context.Context, deploymentValue deploymentInfo, deploymentState state.DeploymentState, profile platform.Profile) (Status, error) {
	return m.startExistingWithBackend(ctx, deploymentValue, deploymentState, profile, nil, "")
}

func (m Manager) startExistingWithBackend(ctx context.Context, deploymentValue deploymentInfo, deploymentState state.DeploymentState, profile platform.Profile, preflighted *networkBackend, expectedHash string) (_ Status, returnErr error) {
	preStartStore := state.Store{Root: deploymentValue.Root}
	selected, selectionErr := committedNodeNames(preStartStore, deploymentState.Resolved, m.Nodes)
	var backend networkBackend
	if preflighted != nil {
		backend = *preflighted
	} else {
		m.report("preflight", "Checking the existing deployment before start")
		var err error
		backend, err = m.preflight(ctx, profile, resolvedNodeSelection(deploymentState.Resolved, selected))
		if err != nil {
			return Status{}, err
		}
	}
	if selectionErr != nil {
		return Status{}, selectionErr
	}
	if err := m.checkCommittedDevices(ctx, preStartStore, deploymentState.Resolved, selected); err != nil {
		return Status{}, err
	}
	selectedSet := nodeNameSet(selected)
	for _, definition := range deploymentState.Resolved.Nodes {
		if _, include := selectedSet[definition.Name]; !include {
			continue
		}
		m.Progress.Report(activity.Event{
			Phase: "guest-ready", Node: definition.Name, Address: definition.Address, State: "queued",
			Message: "waiting for host preparation",
		})
	}
	if _, err := m.statusFor(ctx, deploymentValue, ""); err != nil {
		return Status{}, err
	}
	startableDefinitions := make([]spec.Node, 0, len(deploymentState.Resolved.Nodes))
	for _, definition := range deploymentState.Resolved.Nodes {
		if _, include := selectedSet[definition.Name]; !include {
			continue
		}
		node, err := preStartStore.ReadNode(definition.Name)
		if err != nil {
			return Status{}, err
		}
		if node.Phase == state.Prepared || node.Phase == state.Stopped {
			startableDefinitions = append(startableDefinitions, definition)
		}
	}
	if err := m.ensureSSHAddressesUnused(startableDefinitions); err != nil {
		return Status{}, err
	}
	deploymentLock, err := acquireDeploymentLock(ctx, deploymentValue.Root, false, m.Progress)
	if err != nil {
		return Status{}, err
	}
	defer func() {
		returnErr = lock.JoinRelease(returnErr, deploymentLock, "deployment start lock")
	}()
	if expectedHash != "" {
		if err := checkUpState(preStartStore, expectedHash); err != nil {
			return Status{}, err
		}
		if err := ensureDeploymentState(preStartStore, deploymentState); err != nil {
			return Status{}, err
		}
		m.report("deployment-state", "Updated VM aliases")
	}
	return m.startExistingLocked(ctx, deploymentValue, deploymentState, backend, selected)
}

// The caller holds the deployment lock across disk changes and the subsequent boot.
func (m Manager) startExistingLocked(ctx context.Context, deploymentValue deploymentInfo, deploymentState state.DeploymentState, backend networkBackend, selected []string) (Status, error) {
	preStartStore := state.Store{Root: deploymentValue.Root}
	selectedSet := nodeNameSet(selected)
	sshPath, err := m.lookPath("ssh")
	if err != nil {
		return Status{}, err
	}
	privateKey, knownHosts, _, err := sshkeys.EnsureExistingKeys(ctx, m.runner(), deploymentValue.Root)
	if err != nil {
		return Status{}, err
	}
	lifecycle := nativeLifecycle{RetryGuestSetup: m.retryGuestSetup, Resolved: deploymentState.Resolved, VM: vm.Lifecycle{Runner: m.runner(), QMP: &qmp.Client{Timeout: 5 * time.Second}, SSHUser: deploymentState.Resolved.SSHUser}, Deployment: deploymentValue, Shares: shareSourcesByNode(deploymentState.Resolved), SSHPath: sshPath, PrivateKey: privateKey, KnownHosts: knownHosts, DarwinSocket: backend.DarwinSocket}
	names := make([]string, 0, len(deploymentState.Resolved.Nodes))
	starting := 0
	for _, definition := range deploymentState.Resolved.Nodes {
		if _, include := selectedSet[definition.Name]; !include {
			continue
		}
		node, err := readCommittedForUpdate(preStartStore, definition.Name)
		if err != nil {
			return Status{}, err
		}
		switch node.Phase {
		case state.Running:
			// Recheck readiness without restarting QEMU so a later up converges
			// a prior partial run; --no-wait skips the check.
			if !m.NoWait {
				names = append(names, node.Node)
			}
		case state.Prepared, state.Stopped:
			names = append(names, node.Node)
			starting++
		default:
			return Status{}, interruptedPhaseError(node)
		}
	}
	if len(names) == 0 {
		m.Progress.Report(activity.Event{Phase: "deployment-state", Message: "All selected nodes are already running", Done: true})
		return m.statusForLocked(ctx, deploymentValue, "already running")
	}
	readyTimeout, err := m.readyTimeout(deploymentState.Resolved)
	if err != nil {
		return Status{}, err
	}
	switch {
	case starting == 0:
		m.report("guest-ready", fmt.Sprintf("Checking guest readiness for %d running node(s)", len(names)))
	case m.NoWait:
		m.report("guest-ready", fmt.Sprintf("Starting %d node(s) without waiting for guest readiness", starting))
	default:
		m.report("guest-ready", fmt.Sprintf("Starting %d node(s) and waiting up to %s for guest readiness", starting, readyTimeout))
	}
	outcomes, err := startPrepared(ctx, startOptions{Deployment: deploymentValue, Lifecycle: &lifecycle, Nodes: names, NodeAddresses: resolvedNodeAddresses(deploymentState.Resolved), Concurrency: m.concurrency(len(names)), ReadyTimeout: readyTimeout, NoWait: m.NoWait, Progress: m.Progress})
	if err != nil {
		return Status{}, err
	}
	if failures := startFailures(outcomes); len(failures) > 0 {
		status, statusErr := m.statusForLocked(ctx, deploymentValue, "")
		return statusWithReadiness(status, outcomes), errors.Join(newPartialError(failures, len(outcomes)), statusErr)
	}
	readyMessage := fmt.Sprintf("All %d node(s) are ready", len(outcomes))
	if m.NoWait {
		readyMessage = fmt.Sprintf("QEMU is running for %d node(s); guest readiness was skipped", len(outcomes))
	}
	m.Progress.Report(activity.Event{Phase: "guest-ready", Message: readyMessage, Done: true})
	if starting == 0 {
		status, err := m.statusForLocked(ctx, deploymentValue, "already running")
		return statusWithReadiness(status, outcomes), err
	}
	status, err := m.statusForLocked(ctx, deploymentValue, "started the deployment")
	return statusWithReadiness(status, outcomes), err
}

func (m Manager) Start(ctx context.Context) (Status, error) {
	deploymentValue, err := m.openDeployment(false)
	if err != nil {
		return Status{}, err
	}
	deploymentState, err := (state.Store{Root: deploymentValue.Root}).ReadDeployment()
	if err != nil {
		return Status{}, errors.New("the deployment has no valid state")
	}
	profile, err := m.nativeProfile()
	if err != nil {
		return Status{}, err
	}
	return m.startExisting(ctx, deploymentValue, deploymentState, profile)
}

func (m Manager) Stop(ctx context.Context) (Status, error) {
	return m.stop(ctx, "")
}

// Restart and reload pass the home and exact node selection they preflighted.
func (m Manager) stop(ctx context.Context, rebootRoot string) (_ Status, returnErr error) {
	deploymentValue, err := m.openDeployment(false)
	if err != nil {
		return Status{}, err
	}
	if rebootRoot != "" && rebootRoot != deploymentValue.Root {
		return Status{}, errors.New("selected home changed before restart")
	}
	deploymentLock, err := acquireDeploymentLock(ctx, deploymentValue.Root, false, m.Progress)
	if err != nil {
		return Status{}, err
	}
	defer func() {
		returnErr = lock.JoinRelease(returnErr, deploymentLock, "deployment stop lock")
	}()
	if rebootRoot != "" {
		if err := preflightReboot(state.Store{Root: rebootRoot}, m.Nodes); err != nil {
			return Status{}, err
		}
	}
	return m.stopLocked(ctx, deploymentValue)
}

func (m Manager) stopLocked(ctx context.Context, deploymentValue deploymentInfo) (Status, error) {
	store := state.Store{Root: deploymentValue.Root}
	deploymentState, err := store.ReadDeployment()
	if err != nil {
		return Status{}, err
	}
	names, err := committedNodeNames(store, deploymentState.Resolved, m.Nodes)
	if err != nil {
		return Status{}, err
	}
	lifecycle := nativeLifecycle{RetryGuestSetup: m.retryGuestSetup, VM: vm.Lifecycle{Runner: m.runner(), QMP: &qmp.Client{Timeout: 5 * time.Second}, SSHUser: deploymentState.Resolved.SSHUser}}
	outcomes, err := stopRunning(ctx, stopConfig{
		Deployment: deploymentValue, Lifecycle: lifecycle, Nodes: names, Concurrency: m.concurrency(len(names)),
		Immediate: m.ImmediateStop, NodeAddresses: resolvedNodeAddresses(deploymentState.Resolved), Progress: m.Progress,
	})
	if err != nil {
		return Status{}, err
	}
	failures := make([]NodeFailure, 0)
	for _, outcome := range outcomes {
		if outcome.Error != "" || !outcome.Stopped {
			message := outcome.Error
			if message == "" {
				message = "node did not stop"
			}
			failures = append(failures, NodeFailure{Node: outcome.Node, Stage: "stop", Error: message})
		}
	}
	if len(failures) > 0 {
		return Status{}, newPartialError(failures, len(outcomes))
	}
	return m.statusForLocked(ctx, deploymentValue, "stopped selected nodes")
}

func (m Manager) Restart(ctx context.Context) (Status, error) {
	deploymentValue, err := m.openDeployment(false)
	if err != nil {
		return Status{}, err
	}
	store := state.Store{Root: deploymentValue.Root}
	deploymentState, err := store.ReadDeployment()
	if err != nil {
		return Status{}, errors.New("the deployment has no valid state")
	}
	profile, err := m.nativeProfile()
	if err != nil {
		return Status{}, err
	}
	selected, selectionErr := committedNodeNames(store, deploymentState.Resolved, m.Nodes)
	backend, err := m.preflight(ctx, profile, resolvedNodeSelection(deploymentState.Resolved, selected))
	if err != nil {
		return Status{}, err
	}
	if selectionErr != nil {
		return Status{}, selectionErr
	}
	if err := m.preflightShares(ctx, deploymentValue, store, deploymentState.Resolved, deploymentState.Resolved, selected); err != nil {
		return Status{}, err
	}
	m.Nodes = selected
	if _, err := m.stop(ctx, deploymentValue.Root); err != nil {
		return Status{}, err
	}
	return m.startExistingWithBackend(ctx, deploymentValue, deploymentState, profile, &backend, "")
}
