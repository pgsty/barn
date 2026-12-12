package linuxvm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/pgsty/barn/internal/lock"
	"github.com/pgsty/barn/internal/persistent"
	"github.com/pgsty/barn/internal/process"
	"github.com/pgsty/barn/internal/sshkeys"
	"github.com/pgsty/barn/internal/state"
)

// ensureNoRetainedNodes refuses a key purge while any node artifact remains.
// A node directory counts as retained even when its state cannot be decoded.
func ensureNoRetainedNodes(ctx context.Context, deploymentValue deploymentInfo) error {
	if err := ctx.Err(); err != nil {
		return &sshkeys.PurgeStateError{Reason: fmt.Sprintf("preflight was canceled: %v", err)}
	}
	nodesDir := filepath.Join(deploymentValue.Root, "nodes")
	entries, err := os.ReadDir(nodesDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &sshkeys.PurgeIntegrityError{Reason: fmt.Sprintf("read node artifact directory: %v", err)}
	}
	if len(entries) == 0 {
		return nil
	}
	store := state.Store{Root: deploymentValue.Root}
	retained := 0
	for _, entry := range entries {
		if entry.Name() == ".DS_Store" {
			if err := ownedRegularWithin(nodesDir, filepath.Join(nodesDir, entry.Name())); err != nil {
				return &sshkeys.PurgeIntegrityError{Reason: err.Error()}
			}
			continue
		}
		retained++
		node, readErr := store.ReadNode(entry.Name())
		if readErr != nil {
			continue
		}
		if process.Alive(node.Process.PID) {
			return &sshkeys.PurgeStateError{Reason: fmt.Sprintf("node %s still has a live recorded process pid=%d", node.Node, node.Process.PID)}
		}
		if len(node.DataDisks) > 0 {
			return &sshkeys.PurgeStateError{Reason: fmt.Sprintf("node %s still retains %d data disk(s)", node.Node, len(node.DataDisks))}
		}
	}
	if retained == 0 {
		return nil
	}
	return &sshkeys.PurgeStateError{Reason: fmt.Sprintf("%d retained node artifact(s) remain under %s; destroy them first", retained, nodesDir)}
}

// purgeKeys remains available after a full destroy removes state.json: it refuses
// while node artifacts or retained persistent disks exist, then removes
// exactly the allowlisted key files.
func (m Manager) purgeKeys(ctx context.Context, apply bool) (_ sshkeys.PurgeReport, returnErr error) {
	deploymentValue, err := m.openDeployment(false)
	if err != nil {
		return sshkeys.PurgeReport{}, err
	}
	deploymentLock, err := acquireDeploymentLock(ctx, deploymentValue.Root, false, m.Progress)
	if err != nil {
		return sshkeys.PurgeReport{}, err
	}
	defer func() {
		returnErr = lock.JoinRelease(returnErr, deploymentLock, "deployment key purge lock")
	}()
	return m.purgeKeysLocked(ctx, deploymentValue, apply)
}

func (m Manager) purgeKeysLocked(ctx context.Context, deploymentValue deploymentInfo, apply bool) (sshkeys.PurgeReport, error) {
	if err := guardSnapshotNodes(deploymentValue.Root, nil); err != nil {
		return sshkeys.PurgeReport{}, err
	}
	if err := ensureNoRetainedNodes(ctx, deploymentValue); err != nil {
		return sshkeys.PurgeReport{}, err
	}
	retainedDisks, err := persistent.Inventory(deploymentValue.Root)
	if err != nil {
		return sshkeys.PurgeReport{}, &sshkeys.PurgeIntegrityError{Reason: fmt.Sprintf("inspect retained persistent disks: %v", err)}
	}
	if len(retainedDisks) != 0 {
		return sshkeys.PurgeReport{}, &sshkeys.PurgeStateError{Reason: fmt.Sprintf("%d persistent data disk(s) remain; explicitly delete them before purging keys", len(retainedDisks))}
	}
	return sshkeys.PurgeKeys(deploymentValue.Root, apply)
}
