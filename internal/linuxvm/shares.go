package linuxvm

import (
	"context"
	"errors"
	"fmt"

	"github.com/pgsty/barn/internal/cloudinit"
	"github.com/pgsty/barn/internal/hostshare"
	"github.com/pgsty/barn/internal/qemu"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
)

func openPrivateNodeShares(value deploymentInfo, sharesByNode map[string][]spec.Share, node state.NodeState) (*hostshare.Bundle, error) {
	shares := append([]spec.Share(nil), sharesByNode[node.Node]...)
	bundle, err := hostshare.Open(value.Root, shares)
	if err != nil {
		return nil, fmt.Errorf("open host shares for private node %s: %w", node.Node, err)
	}
	closeOnError := true
	defer func() {
		if closeOnError {
			_ = bundle.Close()
		}
	}()

	prefixFiles := 0
	if node.Invocation.UsesPrivateFD3() {
		prefixFiles = 1
	}
	if err := validatePrivateInheritedLayout(node, prefixFiles, len(shares)); err != nil {
		return nil, err
	}
	if err := bundle.ValidateInvocation(node.Invocation, prefixFiles); err != nil {
		return nil, fmt.Errorf("validate host-share invocation for private node %s: %w", node.Node, err)
	}
	if err := bundle.ValidateQEMUAccess(); err != nil {
		return nil, fmt.Errorf("validate host-share access for private node %s: %w", node.Node, err)
	}
	closeOnError = false
	return bundle, nil
}

func validatePrivateInheritedLayout(node state.NodeState, prefixFiles, shareFiles int) error {
	files := node.Invocation.InheritedFiles
	expected := prefixFiles + shareFiles
	if len(files) != expected {
		return fmt.Errorf("node %s invocation has %d inherited files, expected %d", node.Node, len(files), expected)
	}
	for index, file := range files {
		expectedFD := 3 + index
		if file.FD != expectedFD {
			return fmt.Errorf("node %s inherited file %d uses fd%d, expected fd%d", node.Node, index, file.FD, expectedFD)
		}
		if index < prefixFiles {
			if index != 0 || file.Kind != "private-network" || file.ID != "private" {
				return fmt.Errorf("node %s inherited file %d is not the private-network fd", node.Node, index)
			}
			continue
		}
		if file.Kind != "share" {
			return fmt.Errorf("node %s inherited file %d has unexpected kind %q", node.Node, index, file.Kind)
		}
	}
	return nil
}

func selectedShareSources(value deploymentInfo, resolved spec.Resolved, names []string) error {
	selected := nodeNameSet(names)
	for _, node := range resolved.Nodes {
		if len(selected) != 0 {
			if _, include := selected[node.Name]; !include {
				continue
			}
		}
		if err := hostshare.Validate(value.Root, node.Shares); err != nil {
			return fmt.Errorf("validate host shares for private node %s: %w", node.Name, err)
		}
	}
	return nil
}

// Destructive lifecycle actions must prove that the replacement can reopen
// its sources before stopping or deleting the current VM.
func selectedShareAccess(value deploymentInfo, resolved spec.Resolved, names []string) error {
	for _, node := range resolvedNodeSelection(resolved, names).Nodes {
		bundle, err := hostshare.Open(value.Root, node.Shares)
		if err != nil {
			return err
		}
		if err := errors.Join(bundle.ValidateQEMUAccess(), bundle.Close()); err != nil {
			return fmt.Errorf("validate host-share access for private node %s: %w", node.Name, err)
		}
	}
	return nil
}

func selectedHasShares(resolved spec.Resolved, names []string) bool {
	selected := nodeNameSet(names)
	for _, node := range resolved.Nodes {
		if len(selected) != 0 {
			if _, include := selected[node.Name]; !include {
				continue
			}
		}
		if len(node.Shares) != 0 {
			return true
		}
	}
	return false
}

// The next-boot binary can differ from both PATH and the running binary.
// Probe each one once, with all devices needed by its selected guests.
func (m Manager) checkCommittedDevices(ctx context.Context, store state.Store, resolved spec.Resolved, names []string) error {
	selected := nodeNameSet(names)
	needsShares := make(map[string]bool)
	var binaries []string
	for _, definition := range resolved.Nodes {
		if _, include := selected[definition.Name]; len(selected) > 0 && !include {
			continue
		}
		node, err := store.ReadNode(definition.Name)
		if missingPath(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read node %s for QEMU device checks: %w", definition.Name, err)
		}
		binary := node.Invocation.Binary
		if node.PendingInvocation.Binary != "" {
			binary = node.PendingInvocation.Binary
		}
		if _, seen := needsShares[binary]; !seen {
			binaries = append(binaries, binary)
		}
		needsShares[binary] = needsShares[binary] || len(definition.Shares) > 0
	}
	for _, binary := range binaries {
		if err := m.checkBootDevices(ctx, binary, needsShares[binary]); err != nil {
			return err
		}
	}
	return nil
}

func (m Manager) checkBootDevices(ctx context.Context, binary string, shares bool) error {
	if binary == "" {
		return &CapabilityError{Reason: "cannot check devices without an exact QEMU binary"}
	}
	result, err := m.runner().Run(ctx, binary, "-device", "help")
	if err != nil {
		return &CapabilityError{Reason: fmt.Sprintf("device probe for QEMU %q failed: %v", binary, err)}
	}
	help := string(result.Stdout) + "\n" + string(result.Stderr)
	if shares {
		if err := qemu.ValidateShareDeviceHelp(help); err != nil {
			return &CapabilityError{Reason: fmt.Sprintf("host-share capability unavailable for QEMU %q: %v", binary, err)}
		}
	}
	if err := qemu.ValidateBootDeviceHelp(help); err != nil {
		return &CapabilityError{Reason: fmt.Sprintf("cannot boot with QEMU %q: %v", binary, err)}
	}
	if err := qemu.ValidateTimeDeviceHelp(help); err != nil {
		return &CapabilityError{Reason: fmt.Sprintf("cannot boot with QEMU %q: %v", binary, err)}
	}
	return nil
}

func shareSourcesByNode(resolved spec.Resolved) map[string][]spec.Share {
	result := make(map[string][]spec.Share, len(resolved.Nodes))
	for _, node := range resolved.Nodes {
		result[node.Name] = append([]spec.Share(nil), node.Shares...)
	}
	return result
}

func privateCloudShares(shares []spec.Share) []cloudinit.Share {
	result := make([]cloudinit.Share, 0, len(shares))
	for _, share := range shares {
		result = append(result, cloudinit.Share{Tag: spec.ShareTag(share), Guest: share.Guest, Readonly: share.Readonly})
	}
	return result
}

// preflightShares verifies host-share sources, QEMU 9p device support, and
// real directory access before any lifecycle stop or destroy mutation.
func (m Manager) preflightShares(ctx context.Context, deploymentValue deploymentInfo, store state.Store, persisted, requested spec.Resolved, selected []string) error {
	if err := selectedShareSources(deploymentValue, requested, selected); err != nil {
		return err
	}
	if err := m.checkCommittedDevices(ctx, store, persisted, selected); err != nil {
		return err
	}
	return selectedShareAccess(deploymentValue, requested, selected)
}
