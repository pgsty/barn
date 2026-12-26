package linuxvm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/execx"
	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/naming"
	netpreflight "github.com/pgsty/barn/internal/network/preflight"
	"github.com/pgsty/barn/internal/persistent"
	"github.com/pgsty/barn/internal/platform"
	"github.com/pgsty/barn/internal/process"
	"github.com/pgsty/barn/internal/qemu"
	"github.com/pgsty/barn/internal/qmp"
	"github.com/pgsty/barn/internal/runtimepath"
	"github.com/pgsty/barn/internal/sshconfig"
	"github.com/pgsty/barn/internal/sshkeys"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/timejob"
	"github.com/pgsty/barn/internal/vm"
)

const GlobalSchema = 1

var globalUUIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-8][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`)

// OrphanedQEMU is a verified live Barn Linux QEMU process whose runtime paths
// and argument fingerprint prove Barn launched it, even if its BARN_HOME state
// directory was later deleted outside Barn.
type OrphanedQEMU struct {
	Identity   process.Identity
	Invocation qemu.Invocation
	DataRoot   string
	Node       string
	VMUUID     string
	Address    string
	RuntimeDir string
	QMP        string
	PIDFile    string
	Arch       string
	CPUs       int
	Memory     int64
	SSHPort    uint16
}

type GlobalDiscoverOptions struct {
	BarnVersion     string
	ForNuke         bool
	IncludeEmpty    bool
	CurrentHome     string
	DefaultHome     string
	UserHome        string
	Registry        *state.HomeRegistry
	AdditionalRoots []string
	UID             int
	UIDSet          bool
	Processes       []process.LiveProcess
	ProcessesSet    bool
	InspectTime     func(context.Context) (timejob.Status, error)
}

type GlobalStatus struct {
	Schema       int                `json:"schema"`
	CurrentHome  string             `json:"current_home,omitempty"`
	Summary      GlobalSummary      `json:"summary"`
	Integrations GlobalIntegrations `json:"integrations"`
	Homes        []GlobalHomeStatus `json:"homes"`
}

type GlobalSummary struct {
	Homes         int `json:"homes"`
	RunningHomes  int `json:"running_homes"`
	TotalNodes    int `json:"total_nodes"`
	RunningNodes  int `json:"running_nodes"`
	OrphanedNodes int `json:"orphaned_nodes"`
	ResidualHomes int `json:"residual_homes"`
}

type GlobalIntegrations struct {
	SSHConfig GlobalSSHIntegration  `json:"ssh_config"`
	TimeAuto  GlobalTimeIntegration `json:"time_auto"`
}

type GlobalSSHIntegration struct {
	Installed bool   `json:"installed"`
	Fragment  string `json:"fragment,omitempty"`
	OwnerHome string `json:"owner_home,omitempty"`
}

type GlobalTimeIntegration struct {
	RegisteredHomes bool   `json:"registered_homes,omitempty"`
	Installed       bool   `json:"installed"`
	Active          bool   `json:"active"`
	Scheduler       string `json:"scheduler,omitempty"`
	OwnerHome       string `json:"owner_home,omitempty"`
}

type GlobalHomeStatus struct {
	Root            string             `json:"root"`
	Current         bool               `json:"current"`
	State           string             `json:"state"`
	CIDR            string             `json:"cidr,omitempty"`
	Arch            string             `json:"arch,omitempty"`
	RunningNodes    int                `json:"running_nodes"`
	TotalNodes      int                `json:"total_nodes"`
	PersistentDisks int                `json:"persistent_disks"`
	Snapshots       int                `json:"snapshots,omitempty"`
	HasKeys         bool               `json:"has_keys,omitempty"`
	Note            string             `json:"note,omitempty"`
	Error           string             `json:"error,omitempty"`
	Nodes           []GlobalNodeStatus `json:"nodes,omitempty"`
	processOnly     bool
	scope           *nukeScope
	orphans         []OrphanedQEMU
}

type GlobalNodeStatus struct {
	Name    string `json:"name"`
	VMUUID  string `json:"vm_uuid,omitempty"`
	Address string `json:"address,omitempty"`
	State   string `json:"state"`
	Ready   bool   `json:"ready,omitempty"`
	CPUs    int    `json:"cpus,omitempty"`
	Memory  int64  `json:"memory,omitempty"`
	Arch    string `json:"arch,omitempty"`
	Image   string `json:"image,omitempty"`
	PID     int    `json:"pid,omitempty"`
	SSHPort uint16 `json:"ssh_port,omitempty"`
	QMP     string `json:"qmp,omitempty"`
	Note    string `json:"note,omitempty"`
}

type ForeignAddressOwner struct {
	Root     string
	Node     string
	PID      int
	Orphaned bool
}

type GlobalNukeOptions struct {
	GlobalDiscoverOptions
	Parallelism *int
	Progress    activity.Reporter
	StopOrphan  func(context.Context, OrphanedQEMU) error
	DisableTime func(context.Context, string) (bool, error)
}

type GlobalHomeNukeOutcome struct {
	Root                   string `json:"root"`
	Action                 string `json:"action"`
	DestroyedNodes         int    `json:"destroyed_nodes,omitempty"`
	DeletedPersistentDisks int    `json:"deleted_persistent_disks,omitempty"`
	ReapedOrphans          int    `json:"reaped_orphans,omitempty"`
	Error                  string `json:"error,omitempty"`
}

type GlobalIntegrationStep struct {
	Changed bool   `json:"changed"`
	Action  string `json:"action"`
}

type GlobalNukeIntegrations struct {
	SSHConfig *sshconfig.Result      `json:"ssh_config,omitempty"`
	TimeAuto  *GlobalIntegrationStep `json:"time_auto,omitempty"`
}

type GlobalNukeFailure struct {
	Root  string `json:"root,omitempty"`
	Stage string `json:"stage"`
	Error string `json:"error"`
}

type GlobalNukeResult struct {
	Schema       int                     `json:"schema"`
	State        string                  `json:"state"`
	Message      string                  `json:"message"`
	Homes        []GlobalHomeNukeOutcome `json:"homes"`
	Integrations GlobalNukeIntegrations  `json:"integrations"`
	Warnings     []string                `json:"warnings,omitempty"`
	Failures     []GlobalNukeFailure     `json:"failures,omitempty"`
}

func parseMgmtSSHPort(netdev string) uint16 {
	if !strings.HasPrefix(netdev, "user,id=mgmt") {
		return 0
	}
	for _, part := range strings.Split(netdev, ",") {
		const prefix = "hostfwd=tcp:127.0.0.1:"
		const suffix = "-:22"
		if strings.HasPrefix(part, prefix) && strings.HasSuffix(part, suffix) {
			portText := strings.TrimSuffix(strings.TrimPrefix(part, prefix), suffix)
			parsed, err := strconv.ParseUint(portText, 10, 16)
			if err == nil && parsed > 0 {
				return uint16(parsed)
			}
		}
	}
	return 0
}

func parseDeviceBarnAddress(device string) string {
	if !strings.HasPrefix(device, "virtio-net-pci,") {
		return ""
	}
	hasBarnNetdev := false
	macValue := ""
	for _, part := range strings.Split(device, ",") {
		if part == "netdev=private" || part == "netdev=mgmt" {
			hasBarnNetdev = true
		} else if strings.HasPrefix(part, "mac=") {
			macValue = strings.TrimPrefix(part, "mac=")
		}
	}
	if !hasBarnNetdev || macValue == "" {
		return ""
	}
	address, ok := identity.AddressFromMAC(macValue)
	if !ok {
		return ""
	}
	return address
}

// parseBarnQEMUProcess enforces the four structural invariants that distinguish
// a Barn Linux QEMU process from unrelated user QEMU instances (such as Lima,
// UTM, Podman, or hand-launched VMs).
func parseBarnQEMUProcess(proc process.LiveProcess, uid int) (OrphanedQEMU, bool) {
	if len(proc.Argv) < 2 || (!strings.HasPrefix(filepath.Base(proc.Argv[0]), "qemu-system-") && proc.Argv[0] != platform.RHELQEMUBinary) {
		return OrphanedQEMU{}, false
	}
	args := proc.Argv[1:]
	var name, vmUUID, qmpArg, pidFile, serialArg, address string
	var sshPort uint16
	for index := 0; index < len(args); index++ {
		switch args[index] {
		case "-name":
			if index+1 < len(args) {
				name = args[index+1]
				index++
			}
		case "-uuid":
			if index+1 < len(args) {
				vmUUID = strings.ToLower(args[index+1])
				index++
			}
		case "-qmp":
			if index+1 < len(args) {
				qmpArg = args[index+1]
				index++
			}
		case "-pidfile":
			if index+1 < len(args) {
				pidFile = args[index+1]
				index++
			}
		case "-serial":
			if index+1 < len(args) {
				serialArg = args[index+1]
				index++
			}
		case "-netdev":
			if index+1 < len(args) {
				if port := parseMgmtSSHPort(args[index+1]); port != 0 {
					sshPort = port
				}
				index++
			}
		case "-device":
			if index+1 < len(args) {
				if candidate := parseDeviceBarnAddress(args[index+1]); candidate != "" {
					address = candidate
				}
				index++
			}
		}
	}
	if !naming.ValidNodeName(name) || !globalUUIDPattern.MatchString(vmUUID) {
		return OrphanedQEMU{}, false
	}
	if !strings.HasPrefix(qmpArg, "unix:") {
		return OrphanedQEMU{}, false
	}
	qmpPath, _, _ := strings.Cut(strings.TrimPrefix(qmpArg, "unix:"), ",")
	if filepath.Base(qmpPath) != "qmp.sock" {
		return OrphanedQEMU{}, false
	}
	runtimeDir := filepath.Dir(qmpPath)
	if pidFile != filepath.Join(runtimeDir, "qemu.pid") {
		return OrphanedQEMU{}, false
	}
	if runtimepath.Validate(runtimeDir, name, uid) != nil {
		return OrphanedQEMU{}, false
	}
	if !strings.HasPrefix(serialArg, "file:") {
		return OrphanedQEMU{}, false
	}
	serialPath := strings.TrimPrefix(serialArg, "file:")
	if filepath.Base(serialPath) != "serial.log" {
		return OrphanedQEMU{}, false
	}
	nodeDir := filepath.Dir(serialPath)
	nodesDir := filepath.Dir(nodeDir)
	rawRoot := filepath.Dir(nodesDir)
	if filepath.Base(nodeDir) != name || filepath.Base(nodesDir) != "nodes" || !filepath.IsAbs(rawRoot) || rawRoot == "/" {
		return OrphanedQEMU{}, false
	}
	cleanRoot := filepath.Clean(rawRoot)
	canonicalRoot := fsutil.CanonicalOrClean(cleanRoot)
	if !runtimepath.MatchesRootScope(runtimeDir, canonicalRoot, name, uid) && !runtimepath.MatchesRootScope(runtimeDir, cleanRoot, name, uid) {
		// Before a move the root itself was a directory, but its parents
		// could already be aliases (e.g. /var on macOS).
		original, err := fsutil.ResolveParent(cleanRoot)
		if err != nil || !runtimepath.MatchesRootScope(runtimeDir, original, name, uid) {
			return OrphanedQEMU{}, false
		}
	}
	invocation := qemu.Invocation{Binary: proc.Argv[0], Args: append([]string(nil), args...)}
	resources, _ := qemu.InvocationResources(invocation)
	return OrphanedQEMU{
		Identity:   proc.Identity,
		Invocation: invocation,
		DataRoot:   cleanRoot,
		Node:       name,
		VMUUID:     vmUUID,
		Address:    address,
		RuntimeDir: runtimeDir,
		QMP:        qmpPath,
		PIDFile:    pidFile,
		Arch:       invocationGuestArch(invocation.Binary, invocation.Args),
		CPUs:       resources.CPUs,
		Memory:     resources.Memory,
		SSHPort:    sshPort,
	}, true
}

func resolveDiscoverDefaults(ctx context.Context, opts GlobalDiscoverOptions) (
	uid int,
	currentHome string,
	defaultHome string,
	userHome string,
	registry state.HomeRegistry,
	processes []process.LiveProcess,
	integrations GlobalIntegrations,
	err error,
) {
	uid = os.Geteuid()
	if opts.UIDSet {
		uid = opts.UID
	}
	if opts.ProcessesSet {
		processes = opts.Processes
	} else {
		processes, err = process.ListUserProcesses(uid)
		if err != nil {
			return 0, "", "", "", state.HomeRegistry{}, nil, GlobalIntegrations{}, err
		}
	}
	if opts.CurrentHome != "" {
		currentHome, err = state.ResolveExplicitDataRoot(opts.CurrentHome)
	} else {
		currentHome, err = state.ResolveDataRoot()
	}
	if err != nil {
		return
	}
	if opts.DefaultHome != "" {
		defaultHome, err = state.ResolveExplicitDataRoot(opts.DefaultHome)
		if errors.Is(err, os.ErrNotExist) {
			defaultHome, err = "", nil
		}
	} else {
		defaultHome, err = state.DefaultUserDataRoot()
	}
	if err != nil {
		return
	}
	userHome = opts.UserHome
	if userHome == "" {
		userHome, _ = os.UserHomeDir()
	}
	if opts.Registry != nil {
		registry = *opts.Registry
	} else {
		registry, err = state.DefaultHomeRegistry()
		if err != nil {
			return
		}
	}
	if userHome != "" && filepath.IsAbs(userHome) {
		sshStatus, sshErr := sshconfig.InspectLinuxFragment(userHome, "barn")
		if sshErr != nil {
			err = fmt.Errorf("inspect Linux SSH config: %w", sshErr)
			return
		}
		ownerHome := sshStatus.OwnerHome
		if ownerHome != "" {
			ownerHome = filepath.Clean(ownerHome)
		}
		integrations.SSHConfig = GlobalSSHIntegration{
			Installed: sshStatus.Installed,
			Fragment:  sshStatus.Fragment,
			OwnerHome: ownerHome,
		}
	}
	var timeStatus timejob.Status
	var timeErr error
	if opts.InspectTime != nil {
		timeStatus, timeErr = opts.InspectTime(ctx)
	} else if currentHome != "" {
		if manager, mgrErr := timejob.Current(currentHome); mgrErr == nil {
			timeStatus, timeErr = manager.Status(ctx)
		}
	}
	if timeErr != nil && (timeStatus.Installed || timeStatus.DataRoot != "") {
		err = fmt.Errorf("inspect time synchronization timer: %w", timeErr)
		return
	}
	if timeErr == nil && (timeStatus.Installed || timeStatus.Active) {
		ownerHome := timeStatus.DataRoot
		if timeStatus.RegisteredHomes {
			ownerHome = ""
		}
		if ownerHome != "" {
			ownerHome = filepath.Clean(ownerHome)
		}
		integrations.TimeAuto = GlobalTimeIntegration{
			Installed:       timeStatus.Installed,
			Active:          timeStatus.Active,
			RegisteredHomes: timeStatus.RegisteredHomes,
			Scheduler:       timeStatus.Scheduler,
			OwnerHome:       ownerHome,
		}
	}
	return uid, currentHome, defaultHome, userHome, registry, processes, integrations, nil
}

func hasLinuxKeys(root string) bool {
	keysDir := filepath.Join(root, "keys")
	entries, err := os.ReadDir(keysDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.Name() != ".DS_Store" {
			return true
		}
	}
	return false
}

func hasResidualLinuxFiles(root string) bool {
	for _, name := range []string{"events.jsonl", "time-sync.json", "time-last.json"} {
		if _, err := os.Lstat(filepath.Join(root, name)); err == nil {
			return true
		}
	}
	for _, dir := range []string{"nodes", "disks", "guest-warnings"} {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.Name() != ".DS_Store" {
				return true
			}
		}
	}
	return hasLinuxKeys(root)
}

func countPersistentDisks(root string) (int, error) {
	records, err := persistent.Inspect(root)
	if err != nil {
		return 0, err
	}
	// Reattached disks can have both a retention record and a node record.
	type diskID struct{ node, name string }
	seen := make(map[diskID]struct{}, len(records))
	for _, record := range records {
		seen[diskID{record.Node, record.Name}] = struct{}{}
	}
	store := state.Store{Root: root}
	names, err := store.ListNodes()
	if err != nil {
		return 0, err
	}
	for _, name := range names {
		if name == ".DS_Store" {
			continue
		}
		node, err := store.ReadNode(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("inspect disks for node %s: %w", name, err)
		}
		for _, disk := range node.DataDisks {
			if disk.Persistent {
				seen[diskID{name, disk.Name}] = struct{}{}
			}
		}
	}
	return len(seen), nil
}

func inspectGlobalHome(ctx context.Context, root string, current bool, barnVersion string, liveProcs []OrphanedQEMU) (GlobalHomeStatus, bool, error) {
	home := GlobalHomeStatus{
		Root:    root,
		Current: current,
	}
	rootInfo, statErr := os.Lstat(root)
	if errors.Is(statErr, os.ErrNotExist) {
		if len(liveProcs) == 0 {
			return home, false, nil
		}
		home.State = "orphaned"
		home.orphans = append(home.orphans, liveProcs...)
		for _, proc := range liveProcs {
			home.Nodes = append(home.Nodes, orphanNodeView(proc, "BARN_HOME was deleted; inspect with barn ps"))
			home.RunningNodes++
			home.TotalNodes++
			if home.Arch == "" {
				home.Arch = proc.Arch
			}
		}
		return home, true, nil
	}
	if statErr != nil || !rootInfo.IsDir() {
		if len(liveProcs) == 0 {
			return home, false, nil
		}
		home.State = "orphaned"
		home.orphans = append(home.orphans, liveProcs...)
		for _, proc := range liveProcs {
			home.Nodes = append(home.Nodes, orphanNodeView(proc, "BARN_HOME is unreadable; inspect with barn ps"))
			home.RunningNodes++
			home.TotalNodes++
		}
		return home, true, nil
	}

	diskCount, err := countPersistentDisks(root)
	if err != nil {
		return home, false, fmt.Errorf("inventory persistent disks in %s: %w", root, err)
	}
	home.PersistentDisks = diskCount
	refs, snapshotErr := snapshotInventory(root)
	if snapshotErr != nil {
		home.State = "broken"
		home.Error = snapshotErr.Error()
		return home, true, nil
	}
	home.Snapshots = len(refs)
	home.HasKeys = hasLinuxKeys(root)
	statePath := filepath.Join(root, "state.json")
	if _, stateErr := os.Lstat(statePath); stateErr == nil {
		return inspectAppliedGlobalHome(ctx, home, barnVersion, liveProcs), true, nil
	}

	// No state.json: inspect residual persistent disks, keys, uncommitted nodes, and orphans without creating locks/.
	matchedLive := make(map[int]bool, len(liveProcs))
	store := state.Store{Root: root}
	nodeNames, _ := store.ListNodes()
	for _, nodeName := range nodeNames {
		if nodeName == ".DS_Store" {
			continue
		}
		if recorded, err := store.ReadNode(nodeName); err == nil {
			audit := runtimeIdentityAuditor(time.Second)
			obs, auditErr := audit(ctx, recorded)
			nodeState := string(recorded.Phase)
			pid := 0
			if obs.Live {
				nodeState = string(state.Running)
				pid = recorded.Process.PID
				home.RunningNodes++
				for _, p := range liveProcs {
					if p.Node == nodeName && p.VMUUID == recorded.VMUUID && p.Identity == processIdentity(recorded.Process) {
						matchedLive[pid] = true
					}
				}
			} else if auditErr == nil {
				nodeState = string(state.Stopped)
			}
			resources, _ := qemu.InvocationResources(recorded.Invocation)
			note := "deployment state.json is missing"
			if auditErr != nil {
				note = auditErr.Error()
			}
			home.Nodes = append(home.Nodes, GlobalNodeStatus{
				Name:    recorded.Node,
				VMUUID:  recorded.VMUUID,
				State:   nodeState,
				CPUs:    resources.CPUs,
				Memory:  resources.Memory,
				Arch:    invocationGuestArch(recorded.Invocation.Binary, recorded.Invocation.Args),
				Image:   recorded.Image.Alias,
				PID:     pid,
				SSHPort: recorded.SSHPort,
				QMP:     recorded.Runtime.QMP,
				Note:    note,
			})
			home.TotalNodes++
			continue
		}
		for _, proc := range liveProcs {
			if proc.Node == nodeName {
				matchedLive[proc.Identity.PID] = true
				home.orphans = append(home.orphans, proc)
				home.Nodes = append(home.Nodes, orphanNodeView(proc, "node state is missing; inspect with barn ps"))
				home.RunningNodes++
				home.TotalNodes++
			}
		}
	}
	for _, proc := range liveProcs {
		if matchedLive[proc.Identity.PID] {
			continue
		}
		home.orphans = append(home.orphans, proc)
		home.Nodes = append(home.Nodes, orphanNodeView(proc, "node state is missing; inspect with barn ps"))
		home.RunningNodes++
		home.TotalNodes++
	}
	switch {
	case len(home.orphans) > 0:
		home.State = "orphaned"
	case home.RunningNodes > 0:
		home.State = "running"
	case home.TotalNodes > 0 || home.PersistentDisks > 0 || home.Snapshots > 0 || hasResidualLinuxFiles(root):
		home.State = "residual"
	default:
		home.State = "empty"
	}
	return home, true, nil
}

func inspectAppliedGlobalHome(ctx context.Context, home GlobalHomeStatus, barnVersion string, liveProcs []OrphanedQEMU) GlobalHomeStatus {
	store := state.Store{Root: home.Root}
	deploymentState, readErr := store.ReadDeployment()
	if readErr != nil {
		home.State = "broken"
		home.Error = readErr.Error()
		for _, proc := range liveProcs {
			home.orphans = append(home.orphans, proc)
			home.Nodes = append(home.Nodes, orphanNodeView(proc, "deployment state is invalid"))
			home.RunningNodes++
			home.TotalNodes++
		}
		return home
	}
	if deploymentState.Resolved.Private != nil {
		home.CIDR = deploymentState.Resolved.Private.CIDR
	}
	home.Arch = deploymentState.Resolved.Arch

	versionText := barnVersion
	if versionText == "" {
		versionText = deploymentState.BarnVersion
	}
	status, err := (Manager{DataRoot: home.Root, BarnVersion: versionText}).observeStatus(ctx, deploymentInfo{Root: home.Root}, "", false)
	if err != nil {
		home.State = "broken"
		home.Error = err.Error()
	}
	home.Note = status.Note
	known := make(map[process.Identity]string)
	hasDegraded := err != nil
	for _, node := range status.Nodes {

		if node.State == state.Absent {
			if slices.ContainsFunc(liveProcs, func(proc OrphanedQEMU) bool { return proc.Node == node.Name }) {
				continue
			}
		}
		if home.Arch == "" && node.GuestArch != "" {
			home.Arch = node.GuestArch
		}
		nodeState := string(node.State)
		if node.Error != "" {
			hasDegraded = true
		}
		note := node.Error
		if note == "" && node.SSHPort > 0 && node.State == state.Running {
			note = fmt.Sprintf("ssh 127.0.0.1:%d", node.SSHPort)
		}
		var vmUUID, qmpPath string
		if recorded, recErr := store.ReadNode(node.Name); recErr == nil {
			vmUUID = recorded.VMUUID
			qmpPath = recorded.Runtime.QMP
			id := processIdentity(recorded.Process)
			known[id] = recorded.VMUUID
			active := slices.ContainsFunc(liveProcs, func(proc OrphanedQEMU) bool {
				return proc.Identity == id && proc.Node == node.Name && proc.VMUUID == recorded.VMUUID
			})
			if active || node.Runtime == "running" {
				home.RunningNodes++
			} else if nodeState == string(state.Running) || nodeState == string(state.Starting) || nodeState == string(state.Stopping) {
				nodeState = "unknown"
				hasDegraded = true
			}
		}
		home.Nodes = append(home.Nodes, GlobalNodeStatus{
			Name:    node.Name,
			VMUUID:  vmUUID,
			Address: node.Address,
			State:   nodeState,
			Ready:   node.Ready,
			CPUs:    node.CPUs,
			Memory:  node.Memory,
			Arch:    node.GuestArch,
			Image:   node.Image,
			PID:     node.ProcessID,
			SSHPort: node.SSHPort,
			QMP:     qmpPath,
			Note:    note,
		})
		home.TotalNodes++
	}
	for _, proc := range liveProcs {
		if known[proc.Identity] == proc.VMUUID {
			continue
		}
		home.orphans = append(home.orphans, proc)
		home.Nodes = append(home.Nodes, orphanNodeView(proc, "untracked live QEMU; inspect with barn ps"))
		home.RunningNodes++
		home.TotalNodes++
	}
	switch {
	case len(home.orphans) > 0 && home.RunningNodes == len(home.orphans) && home.State != "broken":
		home.State = "orphaned"
	case home.State == "broken":
	case home.RunningNodes > 0:
		home.State = "running"
	case hasDegraded:
		home.State = "degraded"
	case home.TotalNodes > 0:
		home.State = "stopped"
	default:
		home.State = "empty"
	}
	return home
}

func orphanNodeView(proc OrphanedQEMU, note string) GlobalNodeStatus {
	return GlobalNodeStatus{
		Name:    proc.Node,
		VMUUID:  proc.VMUUID,
		Address: proc.Address,
		State:   "orphaned",
		CPUs:    proc.CPUs,
		Memory:  proc.Memory,
		Arch:    proc.Arch,
		PID:     proc.Identity.PID,
		SSHPort: proc.SSHPort,
		QMP:     proc.QMP,
		Note:    note,
	}
}

// DiscoverGlobal merges kernel process discovery, the user BARN_HOME soft
// ledger, and Linux user integrations into a single read-only view.
func DiscoverGlobal(ctx context.Context, opts GlobalDiscoverOptions) (GlobalStatus, error) {
	uid, currentHome, defaultHome, _, registry, processes, integrations, err := resolveDiscoverDefaults(ctx, opts)
	if err != nil {
		return GlobalStatus{}, err
	}
	// Resolved roots are both the filesystem locations and the deduplication
	// keys. Keep the original process arguments for identity checks only.
	live := make(map[string][]OrphanedQEMU)
	if defaultHome != "" {
		live[defaultHome] = nil
	}
	for _, path := range append([]string{integrations.SSHConfig.OwnerHome, integrations.TimeAuto.OwnerHome}, opts.AdditionalRoots...) {
		if root, err := state.ResolveExplicitDataRoot(path); err == nil {
			live[root] = nil
		}
	}
	registered := make(map[string]state.HomeRecord)
	if registry.Dir != "" {
		records, err := registry.List(ctx)
		if err != nil {
			return GlobalStatus{}, fmt.Errorf("inspect Barn home registry: %w", err)
		}
		for _, record := range records {
			live[record.Root] = nil
			registered[record.Root] = record
		}
	}
	for _, proc := range processes {
		if matched, ok := parseBarnQEMUProcess(proc, uid); ok {
			root, err := state.ResolveExplicitDataRoot(matched.DataRoot)
			if err != nil {
				if opts.ForNuke || !errors.Is(err, os.ErrNotExist) {
					return GlobalStatus{}, err
				}
				// A process can outlive its home link. Keep it visible as
				// an orphan without accepting the link for deletion.
				root = matched.DataRoot
			}
			live[root] = append(live[root], matched)
		}
	}
	roots := []string{currentHome}
	for root := range live {
		if root != currentHome {
			roots = append(roots, root)
		}
	}
	slices.Sort(roots[1:])

	result := GlobalStatus{
		Schema:       GlobalSchema,
		CurrentHome:  currentHome,
		Integrations: integrations,
		Homes:        []GlobalHomeStatus{},
	}
	for _, root := range roots {
		var scope *nukeScope
		if opts.ForNuke {
			scope, err = captureNukeScope(root, live[root])
			if err != nil {
				return result, err
			}
		}
		home, ok, err := inspectGlobalHome(ctx, root, root == currentHome, opts.BarnVersion, live[root])
		if err != nil {
			return result, err
		}
		if !ok {
			continue
		}
		// Loose filenames do not prove this directory still belongs to Barn.
		// A process may outlive its root and an SSH fragment may outlive both.
		_, deploymentErr := os.Lstat(filepath.Join(root, "state.json"))
		if errors.Is(deploymentErr, os.ErrNotExist) && len(home.orphans) > 0 && home.TotalNodes == len(home.orphans) && home.PersistentDisks == 0 && home.Snapshots == 0 && registered[root].RootID == "" {
			home.processOnly = true
		}
		if home.State == "residual" && home.TotalNodes == 0 && home.PersistentDisks == 0 && home.Snapshots == 0 {
			record, exists := registered[root]
			if !exists || record.RootID == "" {
				continue
			}
		}
		if record, ok := registered[root]; ok && record.RootID != "" {
			if matches, err := record.MatchesDirectory(); err != nil {
				return result, err
			} else if !matches {
				return result, fmt.Errorf("data root %s changed during discovery", root)
			}
		}
		if home.State == "empty" && !opts.IncludeEmpty {
			continue
		}
		if scope != nil {
			confirmed, err := captureNukeScope(root, live[root])
			if err != nil {
				return result, err
			}
			if !scope.matches(confirmed) {
				return result, failure.New(failure.Conflict, fmt.Errorf("deployment %s changed during discovery; retry", root))
			}
		}
		home.scope = scope
		result.Homes = append(result.Homes, home)
		result.Summary.Homes++
		if home.RunningNodes > 0 {
			result.Summary.RunningHomes++
		}
		if home.State == "residual" {
			result.Summary.ResidualHomes++
		}
		result.Summary.TotalNodes += home.TotalNodes
		result.Summary.RunningNodes += home.RunningNodes
		result.Summary.OrphanedNodes += len(home.orphans)
	}
	return result, ctx.Err()
}

// ActiveForeignAddresses discovers private IPv4 addresses currently held by
// running Barn Linux VMs in any BARN_HOME other than currentRoot.
func ActiveForeignAddresses(ctx context.Context, currentRoot string) map[string]ForeignAddressOwner {
	status, err := DiscoverGlobal(ctx, GlobalDiscoverOptions{CurrentHome: currentRoot})
	if err != nil {
		return nil
	}
	owners := make(map[string]ForeignAddressOwner)
	for _, home := range status.Homes {
		if home.Current || home.RunningNodes == 0 {
			continue
		}
		for _, node := range home.Nodes {
			if node.Address == "" {
				continue
			}
			if node.State != string(state.Running) && node.State != string(state.Starting) && node.State != string(state.Stopping) && node.State != "orphaned" {
				continue
			}
			if _, exists := owners[node.Address]; !exists {
				owners[node.Address] = ForeignAddressOwner{
					Root:     home.Root,
					Node:     node.Name,
					PID:      node.PID,
					Orphaned: node.State == "orphaned",
				}
			}
		}
	}
	return owners
}

// AnnotateForeignAddressConflicts enriches or inserts address.in_use findings
// when another BARN_HOME's running Linux VM holds one of requestedAddresses.
func AnnotateForeignAddressConflicts(ctx context.Context, currentRoot string, requestedAddresses []string, report *netpreflight.Report) {
	if len(requestedAddresses) == 0 || report == nil {
		return
	}
	AnnotateForeignAddressesWithOwners(requestedAddresses, ActiveForeignAddresses(ctx, currentRoot), report)
}

func AnnotateForeignAddressesWithOwners(requestedAddresses []string, owners map[string]ForeignAddressOwner, report *netpreflight.Report) {
	if len(requestedAddresses) == 0 || len(owners) == 0 || report == nil {
		return
	}
	changed := false
	for _, address := range requestedAddresses {
		owner, ok := owners[address]
		if !ok {
			continue
		}
		evidence := fmt.Sprintf("%s is in use by running Barn node %s", address, owner.Node)
		if owner.Orphaned {
			evidence = fmt.Sprintf("%s is in use by orphaned Barn node %s", address, owner.Node)
		}
		if owner.PID > 0 {
			evidence += fmt.Sprintf(" (pid %d)", owner.PID)
		}
		evidence += fmt.Sprintf(" in BARN_HOME=%s", owner.Root)
		fix := foreignAddressFix(owner)
		updated := false
		for index := range report.Findings {
			if report.Findings[index].Code == "address.in_use" && report.Findings[index].Subject == address {
				report.Findings[index].Evidence = evidence
				report.Findings[index].Fix = fix
				updated = true
				changed = true
			}
		}
		if !updated {
			report.Findings = append(report.Findings, netpreflight.Finding{
				Code:     "address.in_use",
				Severity: netpreflight.Error,
				Class:    netpreflight.Resource,
				Subject:  address,
				Evidence: evidence,
				Fix:      fix,
			})
			changed = true
		}
	}
	if !changed {
		return
	}
	sort.SliceStable(report.Findings, func(i, j int) bool {
		if report.Findings[i].Code == report.Findings[j].Code {
			return report.Findings[i].Subject < report.Findings[j].Subject
		}
		return report.Findings[i].Code < report.Findings[j].Code
	})
	report.Ready = false
	if report.ExitCode < 6 {
		report.ExitCode = 6
	}
}

// GlobalDeploymentInUse refuses privileged network teardown while any Linux
// node in the current BARN_HOME, any registered BARN_HOME, or any orphaned
// Barn QEMU process of the invoking user is running or unreadable.
func GlobalDeploymentInUse(ctx context.Context) error {
	if err := DeploymentInUse(ctx); err != nil {
		return err
	}
	currentRoot, err := state.ResolveDataRoot()
	if err != nil {
		return fmt.Errorf("cannot verify whether a Barn deployment is active: %w", err)
	}
	uid := os.Geteuid()
	processes, err := process.ListUserProcesses(uid)
	if err != nil {
		return fmt.Errorf("inspect running Barn processes: %w", err)
	}
	for _, proc := range processes {
		if matched, ok := parseBarnQEMUProcess(proc, uid); ok {
			return fmt.Errorf("node %s (pid %d) is running in BARN_HOME=%s; inspect with barn ps and stop it first", matched.Node, matched.Identity.PID, matched.DataRoot)
		}
	}
	checked := map[string]bool{currentRoot: true}
	defaultHome, err := state.DefaultUserDataRoot()
	if err != nil {
		return err
	}
	extraRoots := []string{defaultHome}
	registry, err := state.DefaultHomeRegistry()
	if err != nil {
		return err
	}
	records, err := registry.List(ctx)
	if err != nil {
		return fmt.Errorf("inspect Barn home registry: %w", err)
	}
	for _, record := range records {
		extraRoots = append(extraRoots, record.Root)
	}
	for _, root := range extraRoots {
		if root == "" || checked[root] {
			continue
		}
		checked[root] = true
		if _, statErr := os.Lstat(root); errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if err := deploymentInUseForRoot(ctx, root, true); err != nil {
			return err
		}
	}
	return nil
}

func defaultStopOrphan(ctx context.Context, orphan OrphanedQEMU) error {
	lifecycle := vm.Lifecycle{
		Runner: execx.OSRunner{Timeout: 15 * time.Second, OutputLimit: 1 << 20},
		QMP:    &qmp.Client{Timeout: 2 * time.Second},
	}
	if err := lifecycle.StopImmediate(ctx, orphan.QMP, orphan.Node, orphan.VMUUID, orphan.Identity, orphan.Invocation); err != nil {
		return err
	}
	return cleanupRuntime(state.NodeState{
		Node: orphan.Node,
		Runtime: state.RuntimePaths{
			Directory: orphan.RuntimeDir,
			QMP:       orphan.QMP,
			PIDFile:   orphan.PIDFile,
		},
	})
}

// GlobalNukeHasWork reports whether discovered contains any Linux VM, residual
// artifact, orphaned QEMU process, or user-level Linux integration to remove.
func GlobalNukeHasWork(discovered GlobalStatus) bool {
	if discovered.Integrations.SSHConfig.Installed || discovered.Integrations.TimeAuto.Installed || discovered.Integrations.TimeAuto.Active {
		return true
	}
	for _, home := range discovered.Homes {
		if home.State != "empty" {
			return true
		}
	}
	return false
}

// NukeGlobal destroys every discovered Linux deployment, persistent disk, key,
// orphaned Barn Linux QEMU process, and user-level Linux integration across all
// BARN_HOME directories of the current user, while preserving image caches,
// Mac VMs ($BARN_HOME/mac and ~/.ssh/barn-mac_config), and the host network.
func NukeGlobal(ctx context.Context, discovered GlobalStatus, opts GlobalNukeOptions) (GlobalNukeResult, error) {
	_, currentHome, defaultHome, userHome, registry, _, integrations, err := resolveDiscoverDefaults(ctx, opts.GlobalDiscoverOptions)
	if err != nil {
		return GlobalNukeResult{}, err
	}
	result := GlobalNukeResult{
		Schema: GlobalSchema,
		Homes:  []GlobalHomeNukeOutcome{},
	}
	if discovered.CurrentHome != currentHome {
		result.State = "failed"
		result.Message = "nothing was changed"
		return result, failure.New(failure.Conflict, errors.New("current Barn home changed since discovery")).Then("review which Linux VMs and data would be deleted with barn nuke --ask")
	}
	if discovered.Integrations != integrations {
		return result, failure.New(failure.Conflict, errors.New("user integrations changed since discovery; review the scope again"))
	}
	if !GlobalNukeHasWork(discovered) {
		result.State = "unchanged"
		result.Message = "no Linux deployments to nuke; image caches, Mac VMs, and host network remain installed"
		return result, nil
	}

	targets := append([]GlobalHomeStatus(nil), discovered.Homes...)
	sort.Slice(targets, func(i, j int) bool { return targets[i].Root < targets[j].Root })

	var firstErr error
	succeeded := 0
	totalNodes, totalDisks, totalOrphans := 0, 0, 0
	opts.Registry = &registry

	for _, home := range targets {
		if home.State == "empty" {

			continue
		}
		outcome, stage, homeErr := nukeHome(ctx, home, opts)
		if homeErr != nil {
			outcome.Action = "failed"
			outcome.Error = homeErr.Error()
			result.Homes = append(result.Homes, outcome)
			result.Failures = append(result.Failures, GlobalNukeFailure{
				Root:  home.Root,
				Stage: stage,
				Error: homeErr.Error(),
			})
			if firstErr == nil {
				firstErr = homeErr
			}
			continue
		}
		result.Homes = append(result.Homes, outcome)

		if outcome.Action != "unchanged" {
			succeeded++
		}
		totalNodes += outcome.DestroyedNodes
		totalDisks += outcome.DeletedPersistentDisks
		totalOrphans += outcome.ReapedOrphans
	}

	// Keep integrations usable for homes that could not be cleaned up.
	if len(result.Failures) == 0 && discovered.Integrations.SSHConfig.Installed && userHome != "" && filepath.IsAbs(userHome) {
		if _, statErr := os.Lstat(filepath.Join(userHome, ".ssh")); statErr == nil {
			sshRes, sshErr := sshconfig.Remove(userHome, "barn")
			if sshErr != nil {
				result.Warnings = append(result.Warnings, fmt.Sprintf("SSH config cleanup: %v", sshErr))
			} else {
				result.Integrations.SSHConfig = &sshRes
				if sshRes.Changed {
					succeeded++
				}
			}
		} else if !errors.Is(statErr, os.ErrNotExist) && !errors.Is(statErr, syscall.ENOTDIR) {
			result.Warnings = append(result.Warnings, fmt.Sprintf("inspect ~/.ssh: %v", statErr))
		}
	}

	if len(result.Failures) == 0 && (discovered.Integrations.TimeAuto.Installed || discovered.Integrations.TimeAuto.Active) {
		disabled := false
		var disableErr error
		timeRoot := currentHome
		if timeRoot == "" {
			timeRoot = defaultHome
		}
		if opts.DisableTime != nil {
			disabled, disableErr = opts.DisableTime(ctx, timeRoot)
		} else if timeRoot != "" {
			if manager, mgrErr := timejob.Current(timeRoot); mgrErr == nil {
				_, disableErr = manager.Change(ctx, false)
				disabled = disableErr == nil
			} else {
				disableErr = mgrErr
			}
		}
		if disableErr != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("time synchronization timer cleanup: %v", disableErr))
		} else {
			result.Integrations.TimeAuto = &GlobalIntegrationStep{Changed: disabled, Action: "disable"}
			if disabled {
				succeeded++
			}
		}
	}

	if len(result.Failures) > 0 {
		if succeeded > 0 {
			result.State = "partial"
			result.Message = fmt.Sprintf("nuked %d home(s), %d failed; inspect failures for retained artifacts", len(result.Homes)-len(result.Failures), len(result.Failures))
			return result, failure.New(failure.Partial, fmt.Errorf("nuke completed partially: %d Barn home(s) failed (%v)", len(result.Failures), firstErr))
		}
		result.State = "failed"
		result.Message = fmt.Sprintf("nuke failed across %d Barn home(s)", len(result.Failures))
		return result, classifyGlobalNukeError(firstErr)
	}

	result.State = "nuked"
	result.Message = fmt.Sprintf("nuked %d Linux VM(s), %d orphaned VM(s), and %d persistent data disk(s) across %d Barn home(s); image caches, Mac VMs, and host network remain installed",
		totalNodes, totalOrphans, totalDisks, len(result.Homes))
	return result, nil
}

func classifyGlobalNukeError(err error) error {
	if err == nil {
		return nil
	}
	if class, _, _ := failure.Classify(err); class != "" {
		return err
	}
	var integrityErr *sshkeys.PurgeIntegrityError
	if errors.As(err, &integrityErr) {
		return failure.New(failure.Integrity, err)
	}
	if strings.Contains(err.Error(), "unexpected file") || strings.Contains(err.Error(), "will not") {
		return failure.New(failure.Integrity, err)
	}
	return err
}

func foreignAddressFix(owner ForeignAddressOwner) string {
	if owner.Orphaned {
		return "inspect the orphaned process with barn ps and resolve the address conflict before retrying"
	}
	return fmt.Sprintf("BARN_HOME=%s barn stop %s", fsutil.ShellQuote(owner.Root), owner.Node)
}
