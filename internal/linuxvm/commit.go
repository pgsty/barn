package linuxvm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/qemu"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
)

type commitResult struct {
	Deployment state.DeploymentState `json:"deployment"`
	Nodes      []state.NodeState     `json:"nodes"`
	Failed     []string              `json:"failed,omitempty"`
}

func desiredDeploymentState(resolved spec.Resolved, hash, version string, now time.Time) state.DeploymentState {
	return state.DeploymentState{Schema: state.DeploymentSchema, BarnVersion: version, SpecHash: hash, Resolved: resolved, UpdatedAt: now}
}

// envelopeOf strips the node list so deployment-level settings can be compared
// on their own. Any envelope change moves every node's hash and is therefore
// a whole-deployment recreate, never a silent in-place update.
func envelopeOf(value spec.Resolved) spec.Resolved {
	envelope := value
	if value.Private != nil {
		privateNetwork := *value.Private
		envelope.Private = &privateNetwork
	}
	envelope.Nodes = nil
	return envelope
}

// Check the preflight view under the deployment lock before preparing disks
// or publishing aliases. In particular, a stale up must not undo a peer edit.
func checkUpState(store state.Store, expected string) error {
	current, err := store.ReadDeployment()
	if err != nil {
		return err
	}
	if current.SpecHash != expected {
		return failure.New(failure.Conflict, errors.New("deployment changed while preparing up")).Because("deployment_changed").Then("review the inventory and retry up")
	}
	return nil
}

// An up may add nodes or replace definitions whose state was already
// destroyed. A committed VM permits only the exact alias transition derived
// from its current definition. Removal always requires an explicit destroy.
func permittedUpChange(store state.Store, existing, desired spec.Resolved) bool {
	if !reflect.DeepEqual(envelopeOf(existing), envelopeOf(desired)) {
		return false
	}
	desiredNodes := make(map[string]spec.Node, len(desired.Nodes))
	for _, node := range desired.Nodes {
		desiredNodes[node.Name] = node
	}
	for _, current := range existing.Nodes {
		node, kept := desiredNodes[current.Name]
		if !kept {
			return false
		}
		if reflect.DeepEqual(current, node) {
			continue
		}
		committed, err := store.ReadNode(node.Name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !reflect.DeepEqual(withAliases(current, node.Aliases), node) {
			return false
		}
		hash, err := spec.NodeHash(existing, node.Name)
		if err != nil || hash != committed.SpecHash || finishPrepareJournal(store, committed) != nil {
			return false
		}
	}
	return true
}

func ensureDeploymentState(store state.Store, desired state.DeploymentState) error {
	existing, err := store.ReadDeployment()
	if errors.Is(err, os.ErrNotExist) {
		return store.WriteDeployment(desired)
	}
	if err != nil {
		return err
	}
	if existing.SpecHash == desired.SpecHash && reflect.DeepEqual(existing.Resolved, desired.Resolved) {
		return nil
	}
	if !permittedUpChange(store, existing.Resolved, desired.Resolved) {
		return errors.New("will not commit node state over a different deployment state")
	}
	return store.WriteDeployment(desired)
}

func stateForArtifacts(config prepareOptions, deploymentValue deploymentInfo, artifacts nodeArtifacts, journal prepareJournal, version string, now time.Time) (state.NodeState, error) {
	definition, ok := nodeSpec(config.Resolved, artifacts.Name)
	if !ok {
		return state.NodeState{}, fmt.Errorf("resolved spec has no node %s", artifacts.Name)
	}
	nodePlan, ok := config.Plan.Node(artifacts.Name)
	if !ok {
		return state.NodeState{}, fmt.Errorf("plan has no node %s", artifacts.Name)
	}
	baseAlias := definition.Image
	if baseAlias == "" {
		baseAlias = config.Resolved.Image
	}
	base, ok := config.Bases[baseAlias]
	if !ok || base.Digest == "" || base.Release == "" || base.VirtualSize <= 0 {
		return state.NodeState{}, fmt.Errorf("node %s image state metadata is incomplete", artifacts.Name)
	}
	if base.Alias == "" {
		base.Alias = baseAlias
	}
	if journal.Node != artifacts.Name || journal.VMUUID != nodePlan.VMUUID || journal.SpecHash != config.NodeHashes[artifacts.Name] || !journal.Prepared || !reflect.DeepEqual(journal.Invocation, artifacts.Invocation) {
		return state.NodeState{}, errors.New("prepared journal does not match the artifacts/deployment intent")
	}
	dataState := make([]state.DataDisk, 0, len(artifacts.Data))
	for index, data := range artifacts.Data {
		if index >= len(definition.Disks) || definition.Disks[index].Name != data.Name {
			return state.NodeState{}, errors.New("data artifact order/name does not match resolved spec")
		}
		dataState = append(dataState, state.DataDisk{Name: data.Name, Path: data.Path, Serial: data.Serial, Size: data.Size, Mount: data.Mount, Persistent: definition.Disks[index].Persistent})
	}
	forwards := []qemu.Forward{{Bind: "127.0.0.1", Host: config.SSHPorts[artifacts.Name], Guest: 22}}
	for _, forward := range definition.Forwards {
		forwards = append(forwards, qemu.Forward{Bind: forward.Bind, Host: forward.Host, Guest: forward.Guest})
	}
	return state.NodeState{
		Schema: state.NodeSchema, BarnVersion: version,
		Node: artifacts.Name, VMUUID: nodePlan.VMUUID, Phase: state.Prepared, Generation: 1,
		SpecHash: config.NodeHashes[artifacts.Name], GuestSpecHash: config.NodeHashes[artifacts.Name],
		Image:    state.Image{Alias: base.Alias, Release: base.Release, Digest: base.Digest, VirtualSize: base.VirtualSize},
		RootDisk: artifacts.Root, DataDisks: dataState, Seed: artifacts.Seed, NVRAM: artifacts.NVRAM,
		SSHPort: config.SSHPorts[artifacts.Name], Forwards: forwards,
		Runtime:    state.RuntimePaths{Directory: nodePlan.Runtime.Directory, QMP: nodePlan.Runtime.QMP, PIDFile: nodePlan.Runtime.PIDFile},
		Invocation: artifacts.Invocation, CreatedAt: journal.StartedAt, UpdatedAt: now,
	}, nil
}

// commitPrepared makes the prepared transaction durable. It takes no context on
// purpose: a commit interrupted between two node writes would leave the
// deployment half-recorded, so this phase always runs to completion and reports
// per-node outcomes instead of accepting cancellation.
func commitPrepared(deploymentValue deploymentInfo, config prepareOptions, outcomes []prepareOutcome, version string) (commitResult, error) {
	if deploymentValue.Root != config.DeploymentRoot || version == "" {
		return commitResult{}, errors.New("commit config/version identity mismatch")
	}
	now := config.now()
	deploymentState := desiredDeploymentState(config.Resolved, config.SpecHash, version, now)
	store := state.Store{Root: deploymentValue.Root}
	if err := ensureDeploymentState(store, deploymentState); err != nil {
		return commitResult{}, err
	}
	result := commitResult{Deployment: deploymentState, Nodes: []state.NodeState{}}
	for _, outcome := range outcomes {
		if outcome.Error != "" || outcome.Artifacts == nil {
			result.Failed = append(result.Failed, outcome.Node)
			continue
		}
		artifacts := *outcome.Artifacts
		journal, err := readPrepareJournal(artifacts.Journal)
		if err != nil {
			return result, err
		}
		nodeState, err := stateForArtifacts(config, deploymentValue, artifacts, journal, version, now)
		if err != nil {
			return result, err
		}
		if existing, readErr := store.ReadNode(nodeState.Node); readErr == nil {
			if existing.VMUUID != nodeState.VMUUID || existing.SpecHash != nodeState.SpecHash || !reflect.DeepEqual(existing.Invocation, nodeState.Invocation) {
				return result, fmt.Errorf("will not overwrite different node state for %s", nodeState.Node)
			}
		} else if errors.Is(readErr, os.ErrNotExist) {
			if err := store.WriteNode(nodeState); err != nil {
				return result, err
			}
		} else {
			return result, readErr
		}
		journal.StateCommitted = true
		journal.StatePath = filepath.Join(artifacts.NodeDir, "state.json")
		journal.UpdatedAt = config.now()
		if err := writePrepareJournal(artifacts.Journal, journal); err != nil {
			return result, err
		}
		result.Nodes = append(result.Nodes, nodeState)
	}
	return result, nil
}

func finalizePrepared(deploymentValue deploymentInfo, node string) error {
	_, err := readCommittedForUpdate(state.Store{Root: deploymentValue.Root}, node)
	return err
}

// The caller holds the deployment lock. Finish any interrupted commit before
// start or resize can change the invocation or hash that proves its identity.
func readCommittedForUpdate(store state.Store, name string) (state.NodeState, error) {
	node, err := store.ReadNode(name)
	if err != nil {
		return state.NodeState{}, err
	}
	if err := finishPrepareJournal(store, node); err != nil {
		return state.NodeState{}, err
	}
	return node, nil
}

func finishPrepareJournal(store state.Store, node state.NodeState) error {
	nodeDir, err := store.NodeDir(node.Node)
	if err != nil {
		return err
	}
	journalPath := filepath.Join(nodeDir, "private-prepare.json")
	journal, err := readPrepareJournal(journalPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	node, err = nodeFilesAtRoot(store.Root, node)
	if err != nil {
		return err
	}
	// WriteNode is the durable commit. A crash can leave the preceding
	// prepared journal on disk before its StateCommitted rewrite.
	if !journal.Prepared || node.Node != journal.Node || node.VMUUID != journal.VMUUID ||
		node.SpecHash != journal.SpecHash || !node.CreatedAt.Equal(journal.StartedAt) ||
		!reflect.DeepEqual(node.Invocation, journal.Invocation) || !preparedArtifactsMatch(nodeDir, node, journal) {
		return errors.New("prepare journal and node state differ")
	}
	info, err := os.Lstat(journalPath)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("prepare journal became unsafe")
	}
	if err := os.Remove(journalPath); err != nil {
		return err
	}
	return fsutil.SyncDir(nodeDir)
}

func finalizePreparedNodes(deploymentValue deploymentInfo, nodes []state.NodeState) error {
	var returnErr error
	for _, node := range nodes {
		returnErr = errors.Join(returnErr, finalizePrepared(deploymentValue, node.Node))
	}
	return returnErr
}

func preparedArtifactsMatch(dir string, node state.NodeState, journal prepareJournal) bool {
	expected := map[string]string{node.RootDisk: "root-overlay", node.Seed: "seed"}
	if node.NVRAM != "" {
		expected[node.NVRAM] = "nvram"
	}
	for _, disk := range node.DataDisks {
		// Reattached persistent disks are not created by this transaction.
		if disk.Persistent && filepath.Dir(disk.Path) != dir {
			continue
		}
		if _, found := expected[disk.Path]; found || disk.Path != filepath.Join(dir, disk.Name+".qcow2") {
			return false
		}
		expected[disk.Path] = "data-disk"
	}
	for _, artifact := range journal.Completed {
		if expected[artifact.Path] != artifact.Kind {
			return false
		}
		delete(expected, artifact.Path)
	}
	return len(expected) == 0
}
