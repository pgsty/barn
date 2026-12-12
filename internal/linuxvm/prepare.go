package linuxvm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/pgsty/barn/internal/cloudinit"
	"github.com/pgsty/barn/internal/disk"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/hostshare"
	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/persistent"
	"github.com/pgsty/barn/internal/platform"
	"github.com/pgsty/barn/internal/qemu"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
)

type diskOps interface {
	CreateOverlay(context.Context, string, string, int64) (disk.Info, error)
	CreateBlank(context.Context, string, int64) (disk.Info, error)
}

type baseImage struct {
	Path        string
	Alias       string
	Release     string
	Digest      string
	VirtualSize int64
}

type networkBackend struct {
	DarwinSocket      string
	ReconnectMS       int
	DarwinUseFD       bool
	LinuxBridgeHelper string
	NetworkCIDR       string
	HostAddress       string
	DHCPEnd           string
}

type prepareOptions struct {
	DeploymentRoot string
	Resolved       spec.Resolved
	// SpecHash is the whole-deployment drift summary; NodeHashes carries each
	// node's own drift identity (see spec.NodeHash). Seeds, journals, and node
	// state bind to the node hash so peers can be added without touching them.
	SpecHash        string
	NodeHashes      map[string]string
	Plan            deploymentPlan
	Seeds           map[string]cloudinit.Files
	SeedInput       *seedData
	Bases           map[string]baseImage
	SSHPorts        map[string]uint16
	Profile         platform.Profile
	QEMUBinary      string
	Firmware        platform.Firmware
	UseUEFI         bool
	Backend         networkBackend
	Disks           diskOps
	OperationSource uuidSource
	Now             func() time.Time
}

type ownedArtifact struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
}

type prepareJournal struct {
	Schema         int             `json:"schema"`
	OperationID    string          `json:"operation_id"`
	Node           string          `json:"node"`
	VMUUID         string          `json:"vm_uuid"`
	SpecHash       string          `json:"spec_hash"`
	Completed      []ownedArtifact `json:"completed"`
	Invocation     qemu.Invocation `json:"invocation"`
	Prepared       bool            `json:"prepared"`
	StateCommitted bool            `json:"state_committed"`
	StatePath      string          `json:"state_path,omitempty"`
	StartedAt      time.Time       `json:"started_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
}

type dataArtifact struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Serial string `json:"serial"`
	Size   int64  `json:"size"`
	Mount  string `json:"mount"`
}

type nodeArtifacts struct {
	Name        string          `json:"name"`
	NodeDir     string          `json:"node_dir"`
	Journal     string          `json:"journal"`
	Root        string          `json:"root"`
	RootSerial  string          `json:"root_serial"`
	Data        []dataArtifact  `json:"data"`
	Seed        string          `json:"seed"`
	NVRAM       string          `json:"nvram,omitempty"`
	SerialLog   string          `json:"serial_log"`
	Invocation  qemu.Invocation `json:"invocation"`
	ImageDigest string          `json:"image_digest"`
}

type prepareOutcome struct {
	Node      string         `json:"node"`
	Artifacts *nodeArtifacts `json:"artifacts,omitempty"`
	Error     string         `json:"error,omitempty"`
	Reason    string         `json:"reason,omitempty"`
}

func (config prepareOptions) now() time.Time { return nowOrUTC(config.Now) }

func validatePrepareConfig(config prepareOptions) error {
	hasSeeds := config.SeedInput != nil || len(config.Seeds) == len(config.Resolved.Nodes)
	if config.DeploymentRoot == "" || !filepath.IsAbs(config.DeploymentRoot) || config.QEMUBinary == "" || !filepath.IsAbs(config.QEMUBinary) || config.Disks == nil || len(config.Plan.Nodes) != len(config.Resolved.Nodes) || !hasSeeds || len(config.SpecHash) != 64 {
		return errors.New("prepare deployment, QEMU, disks, plan, or seeds are incomplete")
	}
	if config.SeedInput != nil {
		if _, _, err := validateSeedInput(config.Resolved, config.Plan, *config.SeedInput); err != nil {
			return err
		}
	}
	for _, node := range config.Resolved.Nodes {
		if len(config.NodeHashes[node.Name]) != 64 {
			return fmt.Errorf("prepare node hash missing for node %s", node.Name)
		}
	}
	info, err := os.Lstat(config.DeploymentRoot)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
		return errors.New("prepare deployment root must be a real mode-0700 directory")
	}
	if (config.UseUEFI || config.Profile.RequiresUEFI) && (config.Firmware.Code == "" || config.Firmware.Vars == "") {
		return errors.New("prepare platform requires firmware code/vars")
	}
	switch config.Profile.OS {
	case "darwin":
		if !filepath.IsAbs(config.Backend.DarwinSocket) || (!config.Backend.DarwinUseFD && config.Backend.ReconnectMS <= 0) {
			return errors.New("darwin private prepare requires a socket and a selected stream/FD policy")
		}
	case "linux":
		if !filepath.IsAbs(config.Backend.LinuxBridgeHelper) {
			return errors.New("linux private prepare requires an absolute bridge helper")
		}
	default:
		return errors.New("prepare supports Darwin/Linux profiles only")
	}
	return nil
}

func nodeSpec(resolved spec.Resolved, name string) (spec.Node, bool) {
	for _, node := range resolved.Nodes {
		if node.Name == name {
			return node, true
		}
	}
	return spec.Node{}, false
}

func writePrepareJournal(path string, value prepareJournal) error {
	if err := validatePrepareJournal(path, value); err != nil {
		return err
	}
	return fsutil.WriteJSONAtomic(path, value, 0o600)
}

func appendCompleted(path string, journal *prepareJournal, artifact ownedArtifact, now time.Time) error {
	journal.Completed = append(journal.Completed, artifact)
	journal.UpdatedAt = now
	return writePrepareJournal(path, *journal)
}

func copyFirmwareVars(source, target string) error {
	info, err := os.Lstat(source)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("firmware vars source is not a regular non-symlink file")
	}
	temporary, _, err := fsutil.CopyToTemp(source, filepath.Dir(target), ".nvram-*.partial", 0o600, 512<<20)
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(temporary)
		}
	}()
	if err := os.Rename(temporary, target); err != nil {
		return err
	}
	keep = true
	return fsutil.SyncDir(filepath.Dir(target))
}

func privateBackend(config prepareOptions, node plannedNode) *qemu.PrivateNetwork {
	if config.Profile.OS == "darwin" {
		if config.Backend.DarwinUseFD {
			return &qemu.PrivateNetwork{MAC: node.PrivateMAC, FD: 3}
		}
		return &qemu.PrivateNetwork{MAC: node.PrivateMAC, StreamSocket: config.Backend.DarwinSocket, ReconnectMS: config.Backend.ReconnectMS}
	}
	return &qemu.PrivateNetwork{MAC: node.PrivateMAC, Bridge: "barn0", BridgeHelper: config.Backend.LinuxBridgeHelper}
}

func plannedArtifacts(nodeDir, name string) (nodeArtifacts, error) {
	artifacts := nodeArtifacts{Name: name, NodeDir: nodeDir, Journal: filepath.Join(nodeDir, "private-prepare.json"), Root: filepath.Join(nodeDir, "root.qcow2"), Seed: filepath.Join(nodeDir, "seed.iso"), SerialLog: filepath.Join(nodeDir, "serial.log")}
	var err error
	artifacts.RootSerial, err = identity.DiskSerial(name, "root")
	return artifacts, err
}

func buildNodeInvocation(config prepareOptions, nodePlan plannedNode, definition spec.Node, artifacts nodeArtifacts) (qemu.Invocation, error) {
	var firmware *qemu.Firmware
	if artifacts.NVRAM != "" {
		firmware = &qemu.Firmware{Code: config.Firmware.Code, Vars: artifacts.NVRAM}
	}
	qemuData := make([]qemu.Disk, 0, len(artifacts.Data))
	for _, data := range artifacts.Data {
		qemuData = append(qemuData, qemu.Disk{Path: data.Path, Serial: data.Serial})
	}
	forwards := []qemu.Forward{{Bind: "127.0.0.1", Host: config.SSHPorts[definition.Name], Guest: 22}}
	for _, forward := range definition.Forwards {
		forwards = append(forwards, qemu.Forward{Bind: forward.Bind, Host: forward.Host, Guest: forward.Guest})
	}
	return qemu.Build(qemu.Config{
		Profile: config.Profile, Binary: config.QEMUBinary, Name: definition.Name, UUID: nodePlan.VMUUID,
		CPUs: definition.CPUs, Memory: definition.Memory, Firmware: firmware,
		Root: qemu.Disk{Path: artifacts.Root, Serial: artifacts.RootSerial}, Data: qemuData, Seed: artifacts.Seed,
		QMP: nodePlan.Runtime.QMP, PIDFile: nodePlan.Runtime.PIDFile, SerialLog: artifacts.SerialLog,
		MgmtMAC: nodePlan.ManagementMAC, Forwards: forwards, Private: privateBackend(config, nodePlan), Shares: hostshare.QEMU(definition.Shares), Detach: true,
	})
}

// Validate the actual QEMU argument builder without creating a disk. Retained
// disks may be reattached from the persistent store instead of the node slot.
func (config prepareOptions) checkReplacementInvocations(deployment deploymentInfo, requested spec.Resolved, creating []string) error {
	plan, err := buildPlanForRoot(canonicalOrClean(deployment.Root), requested, os.Getuid(), nil, nil)
	if err != nil {
		return err
	}
	config.SSHPorts, err = allocateMissingSSHPorts(requested, creating, make(map[uint16]struct{}), state.Store{Root: deployment.Root})
	if err != nil {
		return err
	}
	for _, name := range creating {
		definition, _ := nodeSpec(requested, name)
		nodePlan, _ := plan.Node(name)
		dir, err := deployment.NodeDir(name)
		if err != nil {
			return err
		}
		artifacts, err := plannedArtifacts(dir, name)
		if err != nil {
			return err
		}
		if config.UseUEFI || config.Profile.RequiresUEFI {
			artifacts.NVRAM = filepath.Join(dir, "nvram.fd")
		}
		for _, diskSpec := range definition.Disks {
			serial, err := identity.DiskSerial(name, diskSpec.Name)
			if err != nil {
				return err
			}
			artifacts.Data = append(artifacts.Data, dataArtifact{Serial: serial, Path: filepath.Join(dir, diskSpec.Name+".qcow2")})
		}
		if _, err := buildNodeInvocation(config, nodePlan, definition, artifacts); err != nil {
			return fmt.Errorf("node %s QEMU preflight: %w", name, err)
		}
	}
	return nil
}

func prepareNode(ctx context.Context, config prepareOptions, name string) (nodeArtifacts, error) {
	if err := validatePrepareConfig(config); err != nil {
		return nodeArtifacts{}, err
	}
	nodePlan, ok := config.Plan.Node(name)
	if !ok {
		return nodeArtifacts{}, fmt.Errorf("plan has no node %s", name)
	}
	definition, ok := nodeSpec(config.Resolved, name)
	if !ok {
		return nodeArtifacts{}, fmt.Errorf("resolved spec has no node %s", name)
	}
	if err := hostshare.Validate(config.DeploymentRoot, definition.Shares); err != nil {
		return nodeArtifacts{}, err
	}
	baseAlias := definition.Image
	if baseAlias == "" {
		baseAlias = config.Resolved.Image
	}
	base, ok := config.Bases[baseAlias]
	if !ok || !filepath.IsAbs(base.Path) || base.Digest == "" {
		return nodeArtifacts{}, fmt.Errorf("node %s has no validated base image", name)
	}
	var seedFiles cloudinit.Files
	if config.SeedInput == nil {
		seedFiles, ok = config.Seeds[name]
		if !ok {
			return nodeArtifacts{}, fmt.Errorf("node %s has no rendered seed", name)
		}
	}
	sshPort := config.SSHPorts[name]
	if sshPort == 0 {
		return nodeArtifacts{}, fmt.Errorf("node %s has no management SSH port", name)
	}
	persistentIdentities, err := privatePersistentDesiredIdentities(privatePrepareDeployment(config), config.Resolved)
	if err != nil {
		return nodeArtifacts{}, err
	}
	if _, err := persistent.ValidateDesired(privatePrepareDeployment(config).Root, persistentIdentities); err != nil {
		return nodeArtifacts{}, err
	}
	operationID, err := identity.NewUUID()
	if config.OperationSource != nil {
		operationID, err = config.OperationSource()
	}
	if err != nil || !identity.ValidUUID(operationID) {
		return nodeArtifacts{}, errors.New("prepare operation UUID is invalid")
	}
	nodesDir := filepath.Join(config.DeploymentRoot, "nodes")
	if err := os.Mkdir(nodesDir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nodeArtifacts{}, err
	}
	if info, err := os.Lstat(nodesDir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
		return nodeArtifacts{}, errors.New("nodes directory is unsafe")
	}
	nodeDir := filepath.Join(nodesDir, name)
	if err := os.Mkdir(nodeDir, 0o700); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return nodeArtifacts{}, fmt.Errorf("create new private node directory: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return nodeArtifacts{}, err
		}
		info, err := os.Lstat(nodeDir)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			return nodeArtifacts{}, fmt.Errorf("preserved unsafe unfinished node directory %s", nodeDir)
		}
		metadata, ok := info.Sys().(*syscall.Stat_t)
		if !ok || metadata.Uid != uint32(os.Geteuid()) {
			return nodeArtifacts{}, fmt.Errorf("preserved unfinished node directory %s owned by another user", nodeDir)
		}
		// An offline prepare may leave a journal after a disk/tool failure, and
		// the user usually edits the inventory before retrying. Reuse the
		// rollback boundary whatever the node's definition is now: it removes
		// only journaled artifacts and refuses committed state, runtime
		// artifacts, and any unrecognized file.
		entries, err := os.ReadDir(nodeDir)
		if err != nil {
			return nodeArtifacts{}, err
		}
		if len(entries) != 0 {
			journal, err := readPrepareJournal(filepath.Join(nodeDir, "private-prepare.json"))
			if err != nil || journal.Node != name {
				names := make([]string, 0, len(entries))
				for _, entry := range entries {
					names = append(names, entry.Name())
				}
				return nodeArtifacts{}, fmt.Errorf("unfinished node directory %s holds files without a readable prepare record (%s); move them away, then retry", nodeDir, strings.Join(names, ", "))
			}
			for _, path := range []string{nodePlan.Runtime.QMP, nodePlan.Runtime.PIDFile} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					return nodeArtifacts{}, fmt.Errorf("unfinished node %s has runtime artifacts; run barn status before retrying", name)
				}
			}
			if _, err := rollbackPrepared(privatePrepareDeployment(config), name, true); err != nil {
				return nodeArtifacts{}, fmt.Errorf("preserved unfinished node %s: %w", name, err)
			}
		} else if err := os.Remove(nodeDir); err != nil {
			// A crash between creating the directory and the first journal
			// write leaves it empty; there is nothing to roll back.
			return nodeArtifacts{}, err
		}
		if err := os.Mkdir(nodeDir, 0o700); err != nil {
			return nodeArtifacts{}, fmt.Errorf("create recovered private node directory: %w", err)
		}
	}
	now := config.now()
	journalPath := filepath.Join(nodeDir, "private-prepare.json")
	journal := prepareJournal{Schema: 1, OperationID: operationID, Node: name, VMUUID: nodePlan.VMUUID, SpecHash: config.NodeHashes[name], StartedAt: now, UpdatedAt: now, Completed: []ownedArtifact{}}
	if err := writePrepareJournal(journalPath, journal); err != nil {
		return nodeArtifacts{}, err
	}
	artifacts, err := plannedArtifacts(nodeDir, name)
	artifacts.ImageDigest = base.Digest
	if err != nil {
		return artifacts, err
	}
	if _, err := config.Disks.CreateOverlay(ctx, base.Path, artifacts.Root, definition.RootDisk); err != nil {
		return artifacts, err
	}
	if err := appendCompleted(journalPath, &journal, ownedArtifact{Kind: "root-overlay", Path: artifacts.Root}, config.now()); err != nil {
		return artifacts, err
	}
	freshDisks := make(map[string]bool)
	for _, diskSpec := range definition.Disks {
		serial, err := identity.DiskSerial(name, diskSpec.Name)
		if err != nil {
			return artifacts, err
		}
		path, created, err := resolvePrivateDataDisk(ctx, config, nodeDir, diskSpec, serial)
		if err != nil {
			return artifacts, err
		}
		artifacts.Data = append(artifacts.Data, dataArtifact{Name: diskSpec.Name, Path: path, Serial: serial, Size: diskSpec.Size, Mount: diskSpec.Mount})
		freshDisks[serial] = created
		if created {
			if err := appendCompleted(journalPath, &journal, ownedArtifact{Kind: "data-disk", Path: path}, config.now()); err != nil {
				return artifacts, err
			}
		}
	}
	if config.SeedInput != nil {
		seedFiles, err = renderNodeSeed(config.Resolved, config.Plan, *config.SeedInput, name, freshDisks)
		if err != nil {
			return artifacts, err
		}
	}
	if err := cloudinit.BuildISO(artifacts.Seed, seedFiles); err != nil {
		return artifacts, err
	}
	if err := appendCompleted(journalPath, &journal, ownedArtifact{Kind: "seed", Path: artifacts.Seed}, config.now()); err != nil {
		return artifacts, err
	}
	if config.UseUEFI || config.Profile.RequiresUEFI {
		artifacts.NVRAM = filepath.Join(nodeDir, "nvram.fd")
		if err := copyFirmwareVars(config.Firmware.Vars, artifacts.NVRAM); err != nil {
			return artifacts, err
		}
		if err := appendCompleted(journalPath, &journal, ownedArtifact{Kind: "nvram", Path: artifacts.NVRAM}, config.now()); err != nil {
			return artifacts, err
		}
	}
	artifacts.Invocation, err = buildNodeInvocation(config, nodePlan, definition, artifacts)
	if err != nil {
		return artifacts, err
	}
	journal.Invocation = artifacts.Invocation
	journal.Prepared = true
	journal.UpdatedAt = config.now()
	if err := writePrepareJournal(journalPath, journal); err != nil {
		return artifacts, err
	}
	return artifacts, nil
}

func prepareSelected(ctx context.Context, config prepareOptions, names []string, concurrency int) []prepareOutcome {
	outcomes := make([]prepareOutcome, len(names))
	runIndexedWorkers(len(names), concurrency, func(index int) {
		name := names[index]
		outcomes[index].Node = name
		if err := ctx.Err(); err != nil {
			outcomes[index].Error = err.Error()
			return
		}
		artifacts, err := prepareNode(ctx, config, name)
		if err != nil {
			outcomes[index].Error, outcomes[index].Reason = err.Error(), failureReason(err)
			return
		}
		outcomes[index].Artifacts = &artifacts
	})
	return outcomes
}

func preparedNames(outcomes []prepareOutcome) []string {
	names := make([]string, 0, len(outcomes))
	for _, outcome := range outcomes {
		if outcome.Artifacts != nil && outcome.Error == "" {
			names = append(names, outcome.Node)
		}
	}
	sort.Strings(names)
	return names
}
