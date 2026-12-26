package linuxvm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/image"
	"github.com/pgsty/barn/internal/network/portalloc"
	"github.com/pgsty/barn/internal/platform"
	"github.com/pgsty/barn/internal/process"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
)

func (m Manager) nodesWithoutCommittedState(nodes []spec.Node) []spec.Node {
	root := ""
	if deploymentValue, err := m.openDeployment(false); err == nil {
		root = deploymentValue.Root
	}
	return nodesWithoutCommittedStateForRoot(root, nodes)
}

// nodesWithoutCommittedStateForRoot filters to the nodes that are not already
// actively running in root — the only ones whose fixed addresses must still be
// silent before boot. A stopped node in root must still detect if another
// BARN_HOME took its private address while it was stopped.
func nodesWithoutCommittedStateForRoot(root string, nodes []spec.Node) []spec.Node {
	if root == "" {
		var err error
		root, err = state.ResolveDataRoot()
		if err != nil {
			return nodes
		}
	}
	store := state.Store{Root: root}
	applied, err := store.ReadDeployment()
	if err != nil {
		return nodes
	}
	addresses := resolvedNodeAddresses(applied.Resolved)
	hashes, err := spec.NodeHashes(applied.Resolved)
	if err != nil {
		return nodes
	}
	result := make([]spec.Node, 0, len(nodes))
	for _, node := range nodes {
		recorded, readErr := store.ReadNode(node.Name)
		if readErr == nil && addresses[node.Name] == node.Address && hashes[node.Name] == recorded.SpecHash &&
			(recorded.Phase == state.Running || recorded.Phase == state.Starting || recorded.Phase == state.Stopping) &&
			process.MatchesLive(processIdentity(recorded.Process), recorded.Invocation) {
			continue
		}
		result = append(result, node)
	}
	return result
}

func selectedNodeNames(resolved spec.Resolved, requested []string) ([]string, error) {
	if len(requested) == 0 {
		result := make([]string, 0, len(resolved.Nodes))
		for _, node := range resolved.Nodes {
			result = append(result, node.Name)
		}
		return result, nil
	}
	known := make(map[string]struct{}, len(resolved.Nodes))
	for _, node := range resolved.Nodes {
		known[node.Name] = struct{}{}
	}
	seen := make(map[string]struct{}, len(requested))
	result := make([]string, 0, len(requested))
	for _, name := range requested {
		if _, ok := known[name]; !ok {
			return nil, UnknownNodeError(name, "deployment", resolved.Nodes)
		}
		if _, duplicate := seen[name]; duplicate {
			return nil, failure.New(failure.Usage, fmt.Errorf("node selection repeats %q", name))
		}
		seen[name] = struct{}{}
		result = append(result, name)
	}
	return result, nil
}

func nodeNameSet(names []string) map[string]struct{} {
	result := make(map[string]struct{}, len(names))
	for _, name := range names {
		result[name] = struct{}{}
	}
	return result
}

func selectedNodeList(names []string, selected map[string]struct{}) []string {
	result := make([]string, 0, len(names))
	for _, name := range names {
		if _, include := selected[name]; include {
			result = append(result, name)
		}
	}
	return result
}

func committedNodeNames(store state.Store, resolved spec.Resolved, names []string) ([]string, error) {
	selected, err := selectedNodeNames(resolved, names)
	if err != nil {
		return nil, err
	}
	explicit := len(names) != 0
	result := make([]string, 0, len(selected))
	for _, name := range selected {
		if _, err := store.ReadNode(name); err == nil {
			result = append(result, name)
		} else if missingPath(err) && !explicit {
			continue
		} else if missingPath(err) {
			return nil, failure.New(failure.Conflict, fmt.Errorf("node %s has not been created", name)).Then("barn up " + name)
		} else {
			return nil, err
		}
	}
	if len(result) == 0 {
		return nil, errors.New("the deployment has no committed nodes")
	}
	return result, nil
}

func missingPath(err error) bool {
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	var pathError *os.PathError
	return errors.As(err, &pathError) && errors.Is(pathError.Err, os.ErrNotExist)
}

func cloneNode(node spec.Node) spec.Node {
	result := node
	result.Aliases = append([]string(nil), node.Aliases...)
	result.IdentityAliases = slices.Clone(node.IdentityAliases)
	result.Disks = append([]spec.Disk(nil), node.Disks...)
	result.Forwards = append([]spec.Forward(nil), node.Forwards...)
	result.Shares = append([]spec.Share(nil), node.Shares...)
	return result
}

func cloneResolved(value spec.Resolved) spec.Resolved {
	result := value
	if value.Private != nil {
		privateNetwork := *value.Private
		result.Private = &privateNetwork
	}
	result.Nodes = make([]spec.Node, len(value.Nodes))
	for index, node := range value.Nodes {
		result.Nodes[index] = cloneNode(node)
	}
	return result
}

func resolvedNodeSelection(value spec.Resolved, names []string) spec.Resolved {
	selected := nodeNameSet(names)
	result := cloneResolved(value)
	result.Nodes = result.Nodes[:0]
	for _, node := range value.Nodes {
		if _, include := selected[node.Name]; include {
			result.Nodes = append(result.Nodes, cloneNode(node))
		}
	}
	return result
}

func allocateMissingSSHPorts(value spec.Resolved, createNames []string, reserved map[uint16]struct{}, store state.Store) (map[string]uint16, error) {
	return allocateMissingSSHPortsWithProbe(value, createNames, reserved, store, func(bind string, port uint16) bool {
		listener, err := net.Listen("tcp", net.JoinHostPort(bind, strconv.Itoa(int(port))))
		if err != nil {
			return false
		}
		_ = listener.Close()
		return true
	})
}

func allocateMissingSSHPortsWithProbe(value spec.Resolved, createNames []string, reserved map[uint16]struct{}, store state.Store, probe func(string, uint16) bool) (map[string]uint16, error) {
	if len(createNames) == 0 {
		return allocateSSHPortsWithProbe(value, reserved, probe)
	}
	createSet := nodeNameSet(createNames)
	ports := make(map[string]uint16, len(value.Nodes))
	available := func(bind string, port uint16) bool {
		if _, exists := reserved[port]; exists {
			return false
		}
		return probe(bind, port)
	}
	for _, definition := range value.Nodes {
		if _, create := createSet[definition.Name]; create {
			continue
		}
		node, err := store.ReadNode(definition.Name)
		if missingPath(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		ports[definition.Name] = node.SSHPort
		reserved[node.SSHPort] = struct{}{}
	}
	for index, definition := range value.Nodes {
		if _, create := createSet[definition.Name]; !create {
			continue
		}
		port, err := portalloc.Choose(uint16(2222+index), func(port uint16) bool { return available("127.0.0.1", port) })
		if err != nil {
			return nil, fmt.Errorf("allocate management SSH for recreated node %s: %w", definition.Name, err)
		}
		reserved[port] = struct{}{}
		ports[definition.Name] = port
	}
	return ports, nil
}

func allocateSSHPortsWithProbe(value spec.Resolved, reserved map[uint16]struct{}, probe func(string, uint16) bool) (map[string]uint16, error) {
	selected := make(map[uint16]struct{}, len(value.Nodes))
	available := func(port uint16) bool {
		if _, exists := reserved[port]; exists {
			return false
		}
		if _, exists := selected[port]; exists {
			return false
		}
		return probe("127.0.0.1", port)
	}
	sshPorts := make(map[string]uint16, len(value.Nodes))
	for index, definition := range value.Nodes {
		port, err := portalloc.Choose(uint16(2222+index), available)
		if err != nil {
			return nil, fmt.Errorf("allocate management SSH for %s: %w", definition.Name, err)
		}
		selected[port] = struct{}{}
		sshPorts[definition.Name] = port
	}
	return sshPorts, nil
}

func aliases(value spec.Resolved) []string {
	seen := make(map[string]struct{})
	result := make([]string, 0)
	for _, node := range value.Nodes {
		alias := node.Image
		if alias == "" {
			alias = value.Image
		}
		if _, exists := seen[alias]; !exists {
			seen[alias] = struct{}{}
			result = append(result, alias)
		}
	}
	return result
}

func canonicalReferenceImage(value string) string {
	ref, err := image.ParseReference(value)
	if err != nil {
		return value
	}
	return image.CanonicalAlias(ref.Image)
}

func ensureSSHAddressesUnused(nodes []spec.Node) error {
	return ensureSSHAddressesUnusedWithDial(nodes, func(network, address string) (net.Conn, error) {
		return net.DialTimeout(network, address, 500*time.Millisecond)
	})
}

func (m Manager) ensureSSHAddressesUnused(nodes []spec.Node) error {
	if m.dialSSHAddressFn != nil {
		return ensureSSHAddressesUnusedWithDial(nodes, m.dialSSHAddressFn)
	}
	currentRoot := ""
	if deploymentValue, err := m.openDeployment(false); err == nil {
		currentRoot = deploymentValue.Root
	}
	if len(nodes) > 0 {
		owners := ActiveForeignAddresses(context.Background(), currentRoot)
		for _, node := range nodes {
			if owner, exists := owners[node.Address]; exists {
				actor := "running Barn node"
				fix := foreignAddressFix(owner)
				if owner.Orphaned {
					actor = "orphaned Barn node"
				}
				pidPart := ""
				if owner.PID > 0 {
					pidPart = fmt.Sprintf(" (pid %d)", owner.PID)
				}
				return failure.New(failure.Resource, fmt.Errorf("%s for node %s is in use by %s %s%s in BARN_HOME=%s",
					node.Address, node.Name, actor, owner.Node, pidPart, owner.Root)).Then(fix)
			}
		}
	}
	return ensureSSHAddressesUnused(nodes)
}

func ensureSSHAddressesUnusedWithDial(nodes []spec.Node, dial func(string, string) (net.Conn, error)) error {
	for _, node := range nodes {
		connection, err := dial("tcp", net.JoinHostPort(node.Address, "22"))
		if err != nil {
			continue
		}
		_ = connection.Close()
		return &CapabilityError{Reason: fmt.Sprintf("private address %s for node %s already accepts SSH before start; stop the conflicting VM or service", node.Address, node.Name)}
	}
	return nil
}

func mergeBootMode(profile platform.Profile, current, alias, candidate string) (string, error) {
	if current != "" && current != candidate {
		return "", errors.New("a deployment does not mix BIOS and UEFI images")
	}
	if profile.RequiresUEFI && candidate != "uefi" {
		return "", &CapabilityError{Reason: fmt.Sprintf("image %s boot=%s is incompatible with required UEFI guest architecture", alias, candidate)}
	}
	return candidate, nil
}

func (m *Manager) resolveBases(ctx context.Context, profile platform.Profile, value spec.Resolved) (map[string]baseImage, string, error) {
	bases := make(map[string]baseImage)
	boot := ""
	for _, alias := range aliases(value) {
		entry, path, metadata, err := m.resolveOneImage(ctx, alias, profile.Arch)
		if err != nil {
			return nil, "", err
		}
		boot, err = mergeBootMode(profile, boot, alias, entry.Boot)
		if err != nil {
			return nil, "", err
		}
		base := baseImage{Path: path, Alias: entry.Alias, Release: entry.Release, Digest: entry.SHA256, VirtualSize: metadata.VirtualSize}
		bases[alias] = base
		if _, exists := bases[entry.Alias]; !exists {
			bases[entry.Alias] = base
		}
	}
	return bases, boot, nil
}

type runtimeDecision struct {
	Profile platform.Profile
	Reason  string
}

func selectRuntime(host platform.Profile, value spec.Resolved) (runtimeDecision, error) {
	guestArch, err := platform.GuestArch(value.Arch, host.Arch)
	if err != nil {
		return runtimeDecision{}, err
	}
	imageNames := aliases(value)
	if len(imageNames) == 0 && value.Image != "" {
		imageNames = []string{value.Image}
	}
	hasEL7, hasEL8 := false, false
	for _, name := range imageNames {
		canonical := canonicalReferenceImage(name)
		hasEL7 = hasEL7 || canonical == "el7"
		hasEL8 = hasEL8 || canonical == "el8"
	}
	if hasEL7 && (host.OS != "linux" || host.Arch != "amd64" || guestArch != "amd64") {
		return runtimeDecision{}, &CapabilityError{Reason: "EL7 is deliberately supported only on native Linux/amd64"}
	}
	emulate := guestArch != host.Arch
	reason := "guest architecture differs from the host"
	if hasEL8 && host.OS == "darwin" && host.Arch == "arm64" && guestArch == "arm64" {
		emulate = true
		reason = "stock EL8 arm64 requires a 64K translation granule unavailable through Apple HVF"
	}
	profile, err := platform.ResolveRuntime(host, guestArch, emulate)
	if err != nil {
		return runtimeDecision{}, err
	}
	if !profile.Emulated {
		reason = ""
	}
	return runtimeDecision{Profile: profile, Reason: reason}, nil
}

func (m Manager) resolveRuntimeQEMU(ctx context.Context, profile platform.Profile, backend networkBackend) (string, networkBackend, error) {
	qemuPath, err := platform.FindQEMUBinary(profile, m.lookPath)
	if err != nil {
		return "", networkBackend{}, err
	}
	if !profile.Emulated {
		return qemuPath, backend, nil
	}
	result, err := m.runner().Run(ctx, qemuPath, "--version")
	if err != nil {
		return "", networkBackend{}, fmt.Errorf("probe selected QEMU version: %w", err)
	}
	version, err := platform.ValidateQEMUVersion(profile, string(result.Stdout)+string(result.Stderr))
	if err != nil {
		return "", networkBackend{}, err
	}
	if profile.OS != "darwin" {
		return qemuPath, backend, nil
	}
	if backend.DarwinSocket == "" {
		return "", networkBackend{}, errors.New("selected Darwin QEMU runtime has no socket_vmnet backend")
	}
	help, err := m.runner().Run(ctx, qemuPath, "-machine", "none", "-netdev", "help")
	if err != nil {
		return "", networkBackend{}, fmt.Errorf("probe selected QEMU network backend: %w", err)
	}
	selected := selectDarwinBackend(version, string(help.Stdout)+string(help.Stderr), backend.DarwinSocket)
	selected.NetworkCIDR, selected.HostAddress, selected.DHCPEnd = backend.NetworkCIDR, backend.HostAddress, backend.DHCPEnd
	if backend.DarwinUseFD {
		selected.DarwinUseFD = true
		selected.ReconnectMS = 0
	}
	return qemuPath, selected, nil
}

func runtimeDriftNodes(store state.Store, resolved spec.Resolved, expected platform.Profile) ([]string, error) {
	drifted := make([]string, 0)
	for _, definition := range resolved.Nodes {
		node, err := store.ReadNode(definition.Name)
		if missingPath(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		arch := invocationGuestArch(node.Invocation.Binary, node.Invocation.Args)
		accel := invocationOption(node.Invocation.Args, "-accel")
		if arch != expected.Arch || accel != expected.Accelerator {
			drifted = append(drifted, definition.Name)
		}
	}
	return drifted, nil
}

func committedNodeUUIDs(store state.Store, resolved spec.Resolved, creating []string) (map[string]string, error) {
	createSet := nodeNameSet(creating)
	result := make(map[string]string)
	for _, definition := range resolved.Nodes {
		if _, create := createSet[definition.Name]; create {
			continue
		}
		node, err := store.ReadNode(definition.Name)
		if missingPath(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		result[node.Node] = node.VMUUID
	}
	return result, nil
}

// preflightBoot resolves startup dependencies before reload/recreate stops a VM.
// Only new/replaced nodes need image downloads; existing disks remain usable offline.
func (m *Manager) preflightBoot(ctx context.Context, requested spec.Resolved, creating []string) (prepareOptions, error) {
	selected, err := selectedNodeNames(requested, m.Nodes)
	if err != nil {
		return prepareOptions{}, err
	}
	profile, err := m.nativeProfile()
	if err != nil {
		return prepareOptions{}, err
	}
	backend, err := m.preflight(ctx, profile, resolvedNodeSelection(requested, selected))
	if err != nil {
		return prepareOptions{}, err
	}
	runtime, err := selectRuntime(profile, requested)
	if err != nil {
		return prepareOptions{}, err
	}
	qemuPath, backend, err := m.resolveRuntimeQEMU(ctx, runtime.Profile, backend)
	if err != nil {
		return prepareOptions{}, err
	}
	if len(creating) > 0 {
		if err := m.checkBootDevices(ctx, qemuPath, selectedHasShares(requested, creating)); err != nil {
			return prepareOptions{}, err
		}
	}
	_, boot, err := m.resolveBootImages(ctx, runtime.Profile, requested, creating)
	if err != nil {
		return prepareOptions{}, err
	}
	if len(creating) != 0 {
		if _, _, err := m.resolveBases(ctx, runtime.Profile, resolvedNodeSelection(requested, creating)); err != nil {
			return prepareOptions{}, err
		}
	}
	firmware, err := m.firmwareForBoot(runtime.Profile, boot)
	if err != nil {
		return prepareOptions{}, err
	}
	for _, binary := range []string{"qemu-img", "ssh"} {
		if _, err := m.lookPath(binary); err != nil {
			return prepareOptions{}, err
		}
	}
	return prepareOptions{Profile: runtime.Profile, QEMUBinary: qemuPath, Backend: backend, Firmware: firmware, UseUEFI: boot == "uefi"}, nil
}
