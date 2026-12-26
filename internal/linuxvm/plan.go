// Package linuxvm builds the deterministic node intent shared by Darwin
// socket_vmnet and Linux bridge runtimes and drives the Linux VM lifecycle.
package linuxvm

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/naming"
	"github.com/pgsty/barn/internal/network/subnet"
	"github.com/pgsty/barn/internal/runtimepath"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
)

type uuidSource func() (string, error)

type plannedNode struct {
	Name          string             `json:"name"`
	Control       bool               `json:"control"`
	Address       string             `json:"address"`
	Aliases       []string           `json:"aliases,omitempty"`
	ManagementMAC string             `json:"management_mac"`
	PrivateMAC    string             `json:"private_mac"`
	VMUUID        string             `json:"vm_uuid"`
	Runtime       state.RuntimePaths `json:"runtime"`
}

type deploymentPlan struct {
	Control string        `json:"control"`
	Nodes   []plannedNode `json:"nodes"`
}

func validateResolved(value spec.Resolved) error {
	if value.Schema != 1 || value.Network != "private" || value.Private == nil || len(value.Nodes) < 1 || value.SSHUser == "" {
		return errors.New("plan requires schema 1, private network, and at least one node")
	}
	if value.Arch != "" && value.Arch != "amd64" && value.Arch != "arm64" {
		return fmt.Errorf("unsupported resolved guest architecture %q", value.Arch)
	}
	if _, err := value.SSHWaitTimeout(); err != nil {
		return err
	}
	layout, err := subnet.Parse(value.Private.CIDR)
	if err != nil || value.Private.HostAddress != layout.HostAddress() || value.Private.DHCPEnd != layout.DHCPEnd() {
		return errors.New("plan network settings are invalid")
	}
	controls := 0
	names := make(map[string]struct{})
	addresses := make(map[string]struct{})
	for _, node := range value.Nodes {
		if !naming.ValidNodeName(node.Name) || !layout.IsStatic(node.Address) {
			return fmt.Errorf("node %q identity, address, or resources are invalid", node.Name)
		}
		if err := spec.ValidateCompute(node.CPUs, node.Memory); err != nil {
			return fmt.Errorf("node %s: %w", node.Name, err)
		}
		if err := spec.ValidateDiskSize(node.RootDisk); err != nil {
			return fmt.Errorf("node %s root: %w", node.Name, err)
		}
		mounts := make(map[string]struct{}, len(node.Disks))
		for _, disk := range node.Disks {
			if err := spec.ValidateDiskSize(disk.Size); err != nil {
				return fmt.Errorf("node %s disk %s: %w", node.Name, disk.Name, err)
			}
			if err := spec.ValidateDiskMount(disk.Mount, value.SSHUser, mounts); err != nil {
				return fmt.Errorf("node %s: %w", node.Name, err)
			}
			mounts[disk.Mount] = struct{}{}
		}
		if _, duplicate := names[node.Name]; duplicate {
			return fmt.Errorf("duplicate private node %q", node.Name)
		}
		if _, duplicate := addresses[node.Address]; duplicate {
			return fmt.Errorf("duplicate private address %q", node.Address)
		}
		names[node.Name] = struct{}{}
		addresses[node.Address] = struct{}{}
		if node.Control {
			controls++
		}
	}
	if controls != 1 {
		return fmt.Errorf("plan requires exactly one control node, got %d", controls)
	}
	for _, node := range value.Nodes {
		for _, alias := range node.Aliases {
			if !naming.ValidDNSName(alias) {
				return fmt.Errorf("node %s has invalid host alias %q", node.Name, alias)
			}
			if _, used := names[alias]; used {
				return fmt.Errorf("node %s alias %q is already a node name or alias", node.Name, alias)
			}
			names[alias] = struct{}{}
		}
	}
	return nil
}

func runtimePathsForRoot(canonicalRoot, node string, uid int) (state.RuntimePaths, error) {
	var directory string
	var err error
	if canonicalRoot != "" {
		directory, err = runtimepath.DirectoryForRoot(canonicalRoot, node, uid)
	} else {
		directory, err = runtimepath.Directory(node, uid)
	}
	if err != nil {
		return state.RuntimePaths{}, err
	}
	return state.RuntimePaths{Directory: directory, QMP: filepath.Join(directory, "qmp.sock"), PIDFile: filepath.Join(directory, "qemu.pid")}, nil
}

// buildPlan derives the deterministic per-node intent. knownUUIDs preserves the
// VM UUIDs of nodes that already have committed state.
func buildPlan(resolved spec.Resolved, ownerUID int, knownUUIDs map[string]string, source uuidSource) (deploymentPlan, error) {
	return buildPlanForRoot("", resolved, ownerUID, knownUUIDs, source)
}

func buildPlanForRoot(canonicalRoot string, resolved spec.Resolved, ownerUID int, knownUUIDs map[string]string, source uuidSource) (deploymentPlan, error) {
	if err := validateResolved(resolved); err != nil {
		return deploymentPlan{}, err
	}
	if ownerUID < 0 {
		return deploymentPlan{}, errors.New("plan owner UID is invalid")
	}
	if source == nil {
		source = identity.NewUUID
	}
	plan := deploymentPlan{Nodes: make([]plannedNode, 0, len(resolved.Nodes))}
	for _, node := range resolved.Nodes {
		vmUUID := knownUUIDs[node.Name]
		if vmUUID == "" {
			generated, err := source()
			if err != nil {
				return deploymentPlan{}, err
			}
			vmUUID = generated
		}
		if !identity.ValidUUID(vmUUID) {
			return deploymentPlan{}, fmt.Errorf("node %s VM UUID is invalid", node.Name)
		}
		managementMAC, err := identity.MAC(node.Address, identity.NICManagement)
		if err != nil {
			return deploymentPlan{}, err
		}
		privateMAC, err := identity.MAC(node.Address, identity.NICPrivate)
		if err != nil {
			return deploymentPlan{}, err
		}
		runtimeValue, err := runtimePathsForRoot(canonicalRoot, node.Name, ownerUID)
		if err != nil {
			return deploymentPlan{}, fmt.Errorf("node %s runtime path: %w", node.Name, err)
		}
		nodePlan := plannedNode{
			Name: node.Name, Control: node.Control, Address: node.Address,
			Aliases: append([]string(nil), node.Aliases...), ManagementMAC: managementMAC,
			PrivateMAC: privateMAC, VMUUID: vmUUID, Runtime: runtimeValue,
		}
		plan.Nodes = append(plan.Nodes, nodePlan)
		if node.Control {
			plan.Control = node.Name
		}
	}
	return plan, nil
}

func (plan deploymentPlan) Node(name string) (plannedNode, bool) {
	for _, node := range plan.Nodes {
		if strings.EqualFold(node.Name, name) {
			return node, true
		}
	}
	return plannedNode{}, false
}
