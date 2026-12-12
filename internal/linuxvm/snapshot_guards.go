package linuxvm

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/image"
	"github.com/pgsty/barn/internal/snapshot"
	"github.com/pgsty/barn/internal/spec"
)

func beforeDeploymentWrite(ctx context.Context, root string) error {
	if err := recoverSnapshots(ctx, root); err != nil {
		return failure.Fallback(failure.Integrity, fmt.Errorf("recover snapshot operation: %w", err))
	}
	return reconcileControlHashes(root)
}

func checkSnapshotPending(root string) error {
	pending, err := (snapshot.Store{Root: root}).Pending()
	if err != nil {
		return err
	}
	if pending {
		return snapshotConflict("snapshot operation in progress or recovery pending in %s", root)
	}
	return nil
}

func snapshotInventory(root string) ([]snapshot.Manifest, error) {
	s := snapshot.Store{Root: root}
	if err := s.CheckLayout(); err != nil {
		return nil, failure.New(failure.Integrity, err)
	}
	all, err := s.List()
	if err != nil {
		return nil, failure.New(failure.Integrity, err)
	}
	return all, verifySnapshotHome(root, all)
}

func verifySnapshotHome(root string, items []snapshot.Manifest) error {
	if len(items) == 0 {
		return nil
	}
	home, _, err := fsutil.ReadBoundedRegular(filepath.Join(root, ".barn-home-id"), 64)
	if err != nil {
		return err
	}
	for _, m := range items {
		if string(home) != m.Home {
			return failure.New(failure.Integrity, errors.New("snapshot home identity mismatch"))
		}
	}
	return nil
}

func guardSnapshotNodes(root string, affected map[string]struct{}) error {
	all, err := snapshotInventory(root)
	if err != nil {
		return err
	}
	var blocked []string
	for _, item := range all {
		for _, n := range item.Nodes {
			if _, ok := affected[n.Name]; ok || affected == nil {
				blocked = append(blocked, item.Name)
				break
			}
		}
	}
	if len(blocked) > 0 {
		return snapshotConflict("operation would invalidate snapshot(s) %s, review and delete them explicitly with barn snapshot delete first", strings.Join(blocked, ", "))
	}
	return nil
}

func guardSnapshotCreate(root string, requested spec.Resolved, creating []string) error {
	all, err := snapshotInventory(root)
	if err != nil {
		return err
	}
	created := nodeNameSet(creating)
	for _, item := range all {
		if item.Scope == "all" && len(item.Nodes) != len(requested.Nodes) {
			return snapshotConflict("snapshot %s requires the original deployment membership", item.Name)
		}
		for _, n := range item.Nodes {
			def, ok := nodeSpec(requested, n.Name)
			_, replacing := created[n.Name]
			if !ok || replacing || def.Control != n.Control {
				return snapshotConflict("snapshot %s requires the original node %s and control role", item.Name, n.Name)
			}
		}
	}
	return nil
}

func snapshotReferences(root string) ([]image.Entry, error) {
	all, err := (snapshot.Store{Root: root}).List()
	if err != nil {
		return nil, err
	}
	var entries []image.Entry
	for _, m := range all {
		for _, node := range m.Nodes {
			im := node.Image
			entries = append(entries, image.Entry{Alias: im.Alias, Release: im.Release, SHA256: im.Digest, CacheFile: image.CacheFile(im.Alias, im.Release, node.Arch, im.Digest)})
		}
	}
	return entries, nil
}

func (m Manager) SnapshotRemovalNote() string {
	if m.confirmedScope == nil || len(m.confirmedScope.snapshots) == 0 {
		return ""
	}
	return fmt.Sprintf(" (also deletes %d snapshot(s): %s)", len(m.confirmedScope.snapshots), strings.Join(m.confirmedScope.snapshots, ", "))
}
