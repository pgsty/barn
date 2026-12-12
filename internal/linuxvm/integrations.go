package linuxvm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/pgsty/barn/internal/hostconfig"
	"github.com/pgsty/barn/internal/lock"
	"github.com/pgsty/barn/internal/openssh"
	"github.com/pgsty/barn/internal/process"
	"github.com/pgsty/barn/internal/qmp"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/sshconfig"
	"github.com/pgsty/barn/internal/sshkeys"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/vm"
)

func integrationHome(home string) (string, error) {
	if home != "" {
		return filepath.Abs(home)
	}
	return os.UserHomeDir()
}

func (m Manager) integrationSnapshot(ctx context.Context) (_ deploymentInfo, _ state.DeploymentState, _ []state.NodeState, returnErr error) {
	deploymentValue, err := m.openDeployment(false)
	if err != nil {
		return deploymentInfo{}, state.DeploymentState{}, nil, err
	}
	// Integrations only read state, which is published atomically: while
	// another command holds the deployment, read without queueing behind it.
	deploymentLock, _, err := tryDeploymentLock(deploymentValue.Root, true)
	if err != nil {
		return deploymentInfo{}, state.DeploymentState{}, nil, err
	}
	defer func() {
		returnErr = lock.JoinRelease(returnErr, deploymentLock, "deployment integration snapshot lock")
	}()
	return m.integrationSnapshotLocked(deploymentValue)
}

func (m Manager) integrationSnapshotLocked(deploymentValue deploymentInfo) (deploymentInfo, state.DeploymentState, []state.NodeState, error) {
	store := state.Store{Root: deploymentValue.Root}
	deploymentState, err := store.ReadDeployment()
	if err != nil {
		return deploymentInfo{}, state.DeploymentState{}, nil, err
	}
	selected, err := committedNodeNames(store, deploymentState.Resolved, m.Nodes)
	if err != nil {
		return deploymentInfo{}, state.DeploymentState{}, nil, err
	}
	selectedSet := nodeNameSet(selected)
	filtered := cloneResolved(deploymentState.Resolved)
	filtered.Nodes = filtered.Nodes[:0]
	nodes := make([]state.NodeState, 0, len(selected))
	for _, definition := range deploymentState.Resolved.Nodes {
		if _, include := selectedSet[definition.Name]; !include {
			continue
		}
		node, err := store.ReadNode(definition.Name)
		if err != nil {
			return deploymentInfo{}, state.DeploymentState{}, nil, err
		}
		expectedHash, hashErr := spec.NodeHash(deploymentState.Resolved, definition.Name)
		if hashErr != nil || node.SpecHash != expectedHash {
			return deploymentInfo{}, state.DeploymentState{}, nil, fmt.Errorf("node %s state does not match its resolved node hash", definition.Name)
		}
		if node.SSHPort == 0 || node.Phase == state.Absent {
			return deploymentInfo{}, state.DeploymentState{}, nil, fmt.Errorf("node %s has no installable SSH endpoint", definition.Name)
		}
		filtered.Nodes = append(filtered.Nodes, cloneNode(definition))
		nodes = append(nodes, node)
	}
	deploymentState.Resolved = filtered
	return deploymentValue, deploymentState, nodes, nil
}

func validateSSHArtifacts(deploymentValue deploymentInfo) (string, string, error) {
	return sshkeys.ValidateSSHArtifacts(deploymentValue.Root)
}

// connectionsLocked is the non-locking provisioning entrypoint. The caller
// must pass the live exclusive deployment lock token and keep it held for the
// complete remote operation, preventing lifecycle changes after validation.
func (m Manager) connectionsLocked(ctx context.Context, deploymentValue deploymentInfo, deploymentLock *lock.File) ([]Connection, error) {
	if err := deploymentLock.ValidateExclusive(deploymentLockPath(deploymentValue.Root)); err != nil {
		return nil, fmt.Errorf("connections require the matching exclusive deployment lock: %w", err)
	}
	_, deploymentState, nodes, err := m.integrationSnapshotLocked(deploymentValue)
	if err != nil {
		return nil, err
	}
	privateKey, knownHosts, err := validateSSHArtifacts(deploymentValue)
	if err != nil {
		return nil, err
	}
	lifecycle := vm.Lifecycle{Runner: m.runner(), QMP: &qmp.Client{Timeout: 5 * time.Second}, SSHUser: deploymentState.Resolved.SSHUser}
	connections := make([]Connection, 0, len(nodes))
	for index, node := range nodes {
		definition := deploymentState.Resolved.Nodes[index]
		if node.Phase != state.Running {
			return nil, notRunningError(node.Node)
		}
		if err := lifecycle.ValidateIdentity(ctx, node.Runtime.QMP, node.Node, node.VMUUID); err != nil {
			return nil, fmt.Errorf("node %s QMP identity does not match: %w", node.Node, err)
		}
		if !process.MatchesLive(processIdentity(node.Process), node.Invocation) {
			return nil, fmt.Errorf("node %s recorded process identity does not match", node.Node)
		}
		connections = append(connections, Connection{
			Node: definition.Name, User: deploymentState.Resolved.SSHUser,
			Host: "127.0.0.1", Port: node.SSHPort,
			PrivateKey: privateKey, KnownHosts: knownHosts, HostKeyAlias: openssh.HostKeyAlias(node.VMUUID),
		})
	}
	return connections, nil
}

func sshConfigEntries(name string, deploymentState state.DeploymentState, nodes []state.NodeState, identityFile, knownHosts string) []sshconfig.Entry {
	entries := make([]sshconfig.Entry, 0, len(nodes))
	for index, definition := range deploymentState.Resolved.Nodes {
		aliases := []string{definition.Name}
		if definition.Address != "" {
			aliases = append(aliases, definition.Address)
		}
		aliases = append(aliases, definition.Aliases...)
		entries = append(entries, sshconfig.Entry{
			Name:         name,
			Node:         definition.Name,
			Aliases:      aliases,
			User:         deploymentState.Resolved.SSHUser,
			Host:         "127.0.0.1",
			Port:         nodes[index].SSHPort,
			Identity:     identityFile,
			KnownHosts:   knownHosts,
			HostKeyAlias: openssh.HostKeyAlias(nodes[index].VMUUID),
		})
	}
	return entries
}

type sshPublication int

const (
	installAliases sshPublication = iota
	refreshOwnedAliases
	removeOwnedAliases
)

// InstallSSHConfig writes all persisted private nodes into one marker-owned
// fragment. Each node is addressable by the explicit fragment prefix, its
// node name, and its fixed private address.
func (m Manager) InstallSSHConfig(ctx context.Context, name, home string) (sshconfig.Result, error) {
	return m.updateSSHConfig(ctx, name, home, installAliases)
}

// ReconcileSSHAfterRemoval refreshes the surviving nodes or removes a
// discarded deployment's aliases without taking over another Barn home.
func (m Manager) ReconcileSSHAfterRemoval(ctx context.Context, name, home string, remaining bool) (sshconfig.Result, error) {
	if remaining {
		return m.updateSSHConfig(ctx, name, home, refreshOwnedAliases)
	}
	return m.updateSSHConfig(ctx, name, home, removeOwnedAliases)
}

func (m Manager) updateSSHConfig(ctx context.Context, name, home string, action sshPublication) (_ sshconfig.Result, returnErr error) {
	home, err := integrationHome(home)
	if err != nil {
		return sshconfig.Result{}, err
	}
	deployment, err := m.openDeployment(false)
	if err != nil {
		return sshconfig.Result{}, err
	}
	// Hold the read lock through publication. Lifecycle integrations run
	// after the mutation lock has been released, possibly after another up.
	held, err := acquireDeploymentLock(ctx, deployment.Root, true, nil)
	if err != nil {
		return sshconfig.Result{}, err
	}
	defer func() { returnErr = lock.JoinRelease(returnErr, held, "SSH publication lock") }()
	if action == removeOwnedAliases {
		if _, err := os.Lstat(filepath.Join(deployment.Root, "state.json")); err == nil {
			return sshconfig.Result{Action: "remove"}, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return sshconfig.Result{}, err
		}
		return sshconfig.RemoveForRoot(ctx, home, name, deployment.Root)
	}
	_, applied, nodes, err := m.integrationSnapshotLocked(deployment)
	if err != nil {
		return sshconfig.Result{}, err
	}
	identityFile, knownHosts, err := validateSSHArtifacts(deployment)
	if err != nil {
		return sshconfig.Result{}, err
	}
	return sshconfig.InstallLinux(ctx, home, deployment.Root, sshConfigEntries(name, applied, nodes, identityFile, knownHosts), action == installAliases)
}

// HostEntries returns the fixed private address, node name, and declared
// profile aliases for the marker-owned /etc/hosts block.
func (m Manager) HostEntries(ctx context.Context) ([]hostconfig.Entry, error) {
	_, deploymentState, _, err := m.integrationSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	entries := make([]hostconfig.Entry, 0, len(deploymentState.Resolved.Nodes))
	for _, definition := range deploymentState.Resolved.Nodes {
		names := make([]string, 0, len(definition.Aliases)+1)
		seen := make(map[string]struct{}, len(definition.Aliases)+1)
		for _, name := range append([]string{definition.Name}, definition.Aliases...) {
			if _, exists := seen[name]; exists {
				continue
			}
			seen[name] = struct{}{}
			names = append(names, name)
		}
		entries = append(entries, hostconfig.Entry{Address: definition.Address, Names: names})
	}
	return entries, nil
}
