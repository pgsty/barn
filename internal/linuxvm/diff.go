package linuxvm

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
)

var ErrRecreateRequired error = failure.New(failure.Conflict, errors.New("recreate required")).Because("recreate_required")

var ErrResizeRequired error = failure.New(failure.Conflict, errors.New("resize required")).Because("resize_required")

// ErrNodesRemoved reports nodes present in deployment state but absent from the
// desired configuration. The absence of a node from a configuration never
// implies destruction; removal is an explicit `barn destroy <node> --force`.
var ErrNodesRemoved error = failure.New(failure.Conflict, errors.New("inventory no longer lists existing node(s)")).Because("nodes_removed")

// resolvedDiff is the node-granular classification of a desired configuration
// against the applied deployment state.
type resolvedDiff struct {
	EnvelopeChanged bool
	Create          []string // desired nodes without committed state: new peers, or the per-node recreate window
	Changed         []string // stateful nodes requiring recreation
	Aliases         []string // can overlap Resize, applied by up
	Resize          []string // CPU/memory changes or root disk growth
	Removed         []string // stateful nodes the desired configuration dropped
	Unchanged       []string
}

func diffResolved(persisted, desired spec.Resolved, hasState func(string) bool) resolvedDiff {
	diff := resolvedDiff{}
	if !equalResolvedEnvelope(persisted, desired) {
		diff.EnvelopeChanged = true
	}
	persistedNodes := make(map[string]spec.Node, len(persisted.Nodes))
	for _, node := range persisted.Nodes {
		persistedNodes[node.Name] = node
	}
	desiredNames := make(map[string]struct{}, len(desired.Nodes))
	for _, node := range desired.Nodes {
		desiredNames[node.Name] = struct{}{}
		current, known := persistedNodes[node.Name]
		stateful := known && hasState(node.Name)
		switch {
		case !stateful:
			diff.Create = append(diff.Create, node.Name)
		case sameEffectiveResolvedNode(persisted, current, desired, node):
			diff.Unchanged = append(diff.Unchanged, node.Name)
		case !canUpdateNode(persisted, current, desired, node):
			diff.Changed = append(diff.Changed, node.Name)
		default:
			if !sameAliases(current.Aliases, node.Aliases) {
				diff.Aliases = append(diff.Aliases, node.Name)
			}
			if current.CPUs != node.CPUs || current.Memory != node.Memory || current.RootDisk != node.RootDisk {
				diff.Resize = append(diff.Resize, node.Name)
			}
		}
	}
	for _, node := range persisted.Nodes {
		if _, kept := desiredNames[node.Name]; !kept && hasState(node.Name) {
			diff.Removed = append(diff.Removed, node.Name)
		}
	}
	return diff
}

// canUpdateNode permits only mutable metadata and supported resource changes.
func canUpdateNode(first spec.Resolved, firstNode spec.Node, second spec.Resolved, secondNode spec.Node) bool {
	firstNode.Aliases, secondNode.Aliases = nil, nil
	firstNode.Image = effectiveNodeImage(first, firstNode)
	secondNode.Image = effectiveNodeImage(second, secondNode)
	if secondNode.RootDisk < firstNode.RootDisk {
		return false
	}
	firstNode.RootDisk, secondNode.RootDisk = 0, 0
	firstNode.CPUs, firstNode.Memory = 0, 0
	secondNode.CPUs, secondNode.Memory = 0, 0
	return sameResolvedNode(firstNode, secondNode)
}

func describeChanges(current, desired spec.Resolved, selected map[string]struct{}) []string {
	changes := make([]string, 0)
	add := func(label string, before, after any) {
		if !reflect.DeepEqual(before, after) {
			changes = append(changes, fmt.Sprintf("%s: %v -> %v", label, before, after))
		}
	}
	add("default image", current.Image, desired.Image)
	add("guest architecture", current.Arch, desired.Arch)
	add("SSH user", current.SSHUser, desired.SSHUser)
	if !reflect.DeepEqual(current.Private, desired.Private) {
		changes = append(changes, "private network changed")
	}
	before := make(map[string]spec.Node, len(current.Nodes))
	for _, node := range current.Nodes {
		before[node.Name] = node
	}
	for _, node := range desired.Nodes {
		old, exists := before[node.Name]
		if _, include := selected[node.Name]; !exists || !include || sameEffectiveResolvedNode(current, old, desired, node) {
			continue
		}
		old, node = alignAutoFilesystems(old, node)
		prefix := node.Name + " "
		add(prefix+"CPU", old.CPUs, node.CPUs)
		add(prefix+"memory (MiB)", old.Memory>>20, node.Memory>>20)
		add(prefix+"root disk (GiB)", old.RootDisk/spec.GiB, node.RootDisk/spec.GiB)
		add(prefix+"image", effectiveNodeImage(current, old), effectiveNodeImage(desired, node))
		add(prefix+"address", old.Address, node.Address)
		add(prefix+"control node", old.Control, node.Control)
		if !sameAliases(old.Aliases, node.Aliases) {
			add(prefix+"aliases", old.Aliases, node.Aliases)
		}
		for _, item := range []struct {
			name          string
			before, after any
		}{
			{"data disks", old.Disks, node.Disks}, {"shared directories", old.Shares, node.Shares},
			{"port forwards", old.Forwards, node.Forwards},
		} {
			if !reflect.DeepEqual(item.before, item.after) {
				changes = append(changes, prefix+item.name+" changed")
			}
		}
	}
	return changes
}

func effectiveNodeImage(resolved spec.Resolved, node spec.Node) string {
	if node.Image != "" {
		return node.Image
	}
	return resolved.Image
}

func sameEffectiveResolvedNode(first spec.Resolved, firstNode spec.Node, second spec.Resolved, secondNode spec.Node) bool {
	firstNode.Image = effectiveNodeImage(first, firstNode)
	secondNode.Image = effectiveNodeImage(second, secondNode)
	return sameResolvedNode(firstNode, secondNode)
}

func sameAliases(a, b []string) bool {
	return slices.Equal(a, b) || len(a) == len(b) && slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// Keep one immutable hash input across any number of edits. Returning to the
// initial set restores the original representation, including a nil list.
func withAliases(node spec.Node, aliases []string) spec.Node {
	if sameAliases(node.Aliases, aliases) {
		return node
	}
	if node.IdentityAliases == nil {
		node.IdentityAliases = append([]string{}, node.Aliases...)
	}
	if sameAliases(node.IdentityAliases, aliases) {
		aliases, node.IdentityAliases = node.IdentityAliases, nil
	}
	node.Aliases = append([]string(nil), aliases...)
	return node
}

// Project in-place changes onto the committed representation. This makes
// the plan hash match the result of resize followed by up, including the
// original filesystem chosen for "auto" and the VM's first alias list.
func preserveCommittedDefinitions(store state.Store, applied, desired spec.Resolved) spec.Resolved {
	if !equalResolvedEnvelope(applied, desired) {
		return desired
	}
	previous := make(map[string]spec.Node, len(applied.Nodes))
	for _, node := range applied.Nodes {
		previous[node.Name] = node
	}
	desired.Nodes = append([]spec.Node(nil), desired.Nodes...)
	for i, node := range desired.Nodes {
		old, ok := previous[node.Name]
		if !ok || reflect.DeepEqual(old, node) || !canUpdateNode(applied, old, desired, node) {
			continue
		}
		if _, err := store.ReadNode(node.Name); err == nil {
			updated := withAliases(old, node.Aliases)
			updated.CPUs, updated.Memory, updated.RootDisk = node.CPUs, node.Memory, node.RootDisk
			desired.Nodes[i] = cloneNode(updated)
		}
	}
	return desired
}

func equalResolvedEnvelope(first, second spec.Resolved) bool {
	firstHash, firstErr := spec.Hash(envelopeOf(first))
	secondHash, secondErr := spec.Hash(envelopeOf(second))
	return firstErr == nil && secondErr == nil && firstHash == secondHash
}

// sameResolvedNode compares two definitions of one node. A disk requested as
// "auto" keeps whatever filesystem the guest already formatted, so auto never
// differs from a concrete xfs or ext4 on the other side.
func sameResolvedNode(first, second spec.Node) bool {
	first.IdentityAliases, second.IdentityAliases = nil, nil
	if !sameAliases(first.Aliases, second.Aliases) {
		return false
	}
	first.Aliases, second.Aliases = nil, nil
	first, second = alignAutoFilesystems(first, second)
	firstData, firstErr := spec.CanonicalJSON(spec.Resolved{Nodes: []spec.Node{first}})
	secondData, secondErr := spec.CanonicalJSON(spec.Resolved{Nodes: []spec.Node{second}})
	return firstErr == nil && secondErr == nil && string(firstData) == string(secondData)
}

func alignAutoFilesystems(first, second spec.Node) (spec.Node, spec.Node) {
	first.Disks = append([]spec.Disk(nil), first.Disks...)
	second.Disks = append([]spec.Disk(nil), second.Disks...)
	index := make(map[string]int, len(first.Disks))
	for i, disk := range first.Disks {
		index[disk.Name] = i
	}
	for j, disk := range second.Disks {
		i, ok := index[disk.Name]
		if !ok {
			continue
		}
		if autoFilesystem(first.Disks[i].Filesystem) || autoFilesystem(disk.Filesystem) {
			first.Disks[i].Filesystem = ""
			second.Disks[j].Filesystem = ""
		}
	}
	return first, second
}

// autoFilesystem accepts both spellings of "let the guest choose": the inventory
// says auto, the resolved spec leaves the field empty.
func autoFilesystem(value string) bool { return value == "" || value == "auto" }

// up and reload apply additions, starts and alias edits. All other changes
// require an explicit resize, recreate or destroy.
func refuseDrift(diff resolvedDiff) error {
	if diff.EnvelopeChanged {
		return failure.WithNext(fmt.Errorf("%w: deployment-level settings changed", ErrRecreateRequired), "barn plan, then barn recreate")
	}
	if len(diff.Removed) != 0 {
		return failure.WithNext(fmt.Errorf("%w: %s; Barn never destroys a node because it left the inventory", ErrNodesRemoved, strings.Join(diff.Removed, ", ")), "barn destroy "+strings.Join(diff.Removed, " ")+", or add them back to the inventory")
	}
	if len(diff.Changed) != 0 {
		return fmt.Errorf("%w: node(s) %s changed; run `barn plan` to review, then `barn recreate %s`", ErrRecreateRequired, strings.Join(diff.Changed, ", "), strings.Join(diff.Changed, " "))
	}
	if len(diff.Resize) != 0 {
		return fmt.Errorf("%w: node(s) %s changed CPU, memory or root capacity; run `barn resize %s`", ErrResizeRequired, strings.Join(diff.Resize, ", "), strings.Join(diff.Resize, " "))
	}
	return nil
}
