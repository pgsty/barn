package linuxvm

import (
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/pgsty/barn/internal/cloudinit"
	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/spec"
)

type seedData struct {
	FreshDisks map[string]map[string]bool
	PublicKey  string
	PrivateKey string
	SpecHashes map[string]string
	Generation map[string]uint64
}

func prefixLength(cidr string) (int, error) {
	_, networkValue, err := net.ParseCIDR(cidr)
	if err != nil {
		return 0, err
	}
	ones, bits := networkValue.Mask.Size()
	if bits != 32 {
		return 0, errors.New("seed requires IPv4 network")
	}
	return ones, nil
}

func deploymentHosts(resolved spec.Resolved) []cloudinit.Host {
	hosts := make([]cloudinit.Host, 0, len(resolved.Nodes)*2)
	for _, node := range resolved.Nodes {
		hosts = append(hosts, cloudinit.Host{Name: node.Name, Address: node.Address})
		for _, alias := range node.Aliases {
			hosts = append(hosts, cloudinit.Host{Name: alias, Address: node.Address})
		}
	}
	return hosts
}

func cloudDisks(node spec.Node) ([]cloudinit.Disk, error) {
	result := make([]cloudinit.Disk, 0, len(node.Disks))
	for _, disk := range node.Disks {
		serial, err := identity.DiskSerial(node.Name, disk.Name)
		if err != nil {
			return nil, err
		}
		filesystem := disk.Filesystem
		if filesystem == "" {
			filesystem = "auto"
		}
		result = append(result, cloudinit.Disk{Serial: serial, Mount: disk.Mount, Filesystem: filesystem})
	}
	return result, nil
}

func validateSeedInput(resolved spec.Resolved, plan deploymentPlan, input seedData) (int, []cloudinit.Host, error) {
	if err := validateResolved(resolved); err != nil {
		return 0, nil, err
	}
	if len(plan.Nodes) != len(resolved.Nodes) || strings.TrimSpace(input.PublicKey) == "" {
		return 0, nil, errors.New("seed plan or public key is incomplete")
	}
	for _, nodeSpec := range resolved.Nodes {
		if len(input.SpecHashes[nodeSpec.Name]) != 64 {
			return 0, nil, fmt.Errorf("seed node hash missing for node %s", nodeSpec.Name)
		}
	}
	prefix, err := prefixLength(resolved.Private.CIDR)
	if err != nil {
		return 0, nil, err
	}
	return prefix, deploymentHosts(resolved), nil
}

func renderNodeSeedPrepared(resolved spec.Resolved, plan deploymentPlan, input seedData, definition spec.Node, prefix int, hosts []cloudinit.Host, fresh map[string]bool) (cloudinit.Files, error) {
	nodePlan, ok := plan.Node(definition.Name)
	if !ok || nodePlan.Address != definition.Address {
		return cloudinit.Files{}, fmt.Errorf("seed plan missing node %s", definition.Name)
	}
	generation := input.Generation[definition.Name]
	if generation == 0 {
		return cloudinit.Files{}, fmt.Errorf("seed generation missing for node %s", definition.Name)
	}
	disks, err := cloudDisks(definition)
	if err != nil {
		return cloudinit.Files{}, err
	}
	for index := range disks {
		disks[index].Fresh = fresh[disks[index].Serial]
	}
	privateKey := ""
	// Seed the deployment key into the control node from its first boot.
	// A single-node deployment can later grow without rewriting or restarting
	// that node; withholding the key until a peer exists would make the new
	// peers unreachable from the Pigsty admin node after additive scale-out.
	if definition.Control {
		privateKey = input.PrivateKey
		if privateKey == "" {
			return cloudinit.Files{}, errors.New("control seed requires the deployment private key")
		}
	}
	files, err := cloudinit.Render(cloudinit.Input{
		Node: definition.Name, Hostname: definition.Name,
		Generation: generation, SpecHash: input.SpecHashes[definition.Name], SSHUser: resolved.SSHUser,
		PublicKey: strings.TrimSpace(input.PublicKey), PrivateKey: privateKey,
		Control: definition.Control, MgmtMAC: nodePlan.ManagementMAC,
		Private: &cloudinit.PrivateNetwork{MAC: nodePlan.PrivateMAC, Address: definition.Address, Prefix: prefix, HostAddress: resolved.Private.HostAddress},
		Hosts:   hosts, Disks: disks, Shares: privateCloudShares(definition.Shares),
	})
	if err != nil {
		return cloudinit.Files{}, fmt.Errorf("render private seed for %s: %w", definition.Name, err)
	}
	return files, nil
}

func renderNodeSeed(resolved spec.Resolved, plan deploymentPlan, input seedData, name string, fresh map[string]bool) (cloudinit.Files, error) {
	prefix, hosts, err := validateSeedInput(resolved, plan, input)
	if err != nil {
		return cloudinit.Files{}, err
	}
	definition, ok := nodeSpec(resolved, name)
	if !ok {
		return cloudinit.Files{}, fmt.Errorf("resolved spec has no node %s", name)
	}
	if fresh == nil {
		fresh = input.FreshDisks[name]
	}
	return renderNodeSeedPrepared(resolved, plan, input, definition, prefix, hosts, fresh)
}

func renderSeeds(resolved spec.Resolved, plan deploymentPlan, input seedData) (map[string]cloudinit.Files, error) {
	prefix, hosts, err := validateSeedInput(resolved, plan, input)
	if err != nil {
		return nil, err
	}
	result := make(map[string]cloudinit.Files, len(resolved.Nodes))
	for _, definition := range resolved.Nodes {
		files, err := renderNodeSeedPrepared(resolved, plan, input, definition, prefix, hosts, input.FreshDisks[definition.Name])
		if err != nil {
			return nil, err
		}
		result[definition.Name] = files
	}
	return result, nil
}
