package linuxvm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/process"
	"github.com/pgsty/barn/internal/qemu"
	"github.com/pgsty/barn/internal/runtimepath"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/vm"
)

type stopLifecycle interface {
	Stop(context.Context, state.NodeState, time.Duration) error
	StopImmediate(context.Context, state.NodeState) error
}

func (l nativeLifecycle) Stop(ctx context.Context, node state.NodeState, timeout time.Duration) error {
	return l.VM.Stop(ctx, node.Runtime.QMP, node.Node, node.VMUUID, processIdentity(node.Process), node.Invocation, timeout)
}

func (l nativeLifecycle) StopImmediate(ctx context.Context, node state.NodeState) error {
	return l.VM.StopImmediate(ctx, node.Runtime.QMP, node.Node, node.VMUUID, processIdentity(node.Process), node.Invocation)
}

type stopConfig struct {
	Deployment     deploymentInfo
	Lifecycle      stopLifecycle
	Nodes          []string
	NodeAddresses  map[string]string
	Progress       activity.Reporter
	Concurrency    int
	GuestTimeout   time.Duration
	Immediate      bool
	CleanupRuntime func(state.NodeState) error
	Now            func() time.Time
}

type stopOutcome struct {
	Node    string `json:"node"`
	Stopped bool   `json:"stopped"`
	Error   string `json:"error,omitempty"`
}

func (config stopConfig) now() time.Time { return nowOrUTC(config.Now) }

// A prepared node may share a runtime path with a different BARN_HOME.
// Never unlink a listening socket or a pidfile that still has a live owner.
func checkRuntimeUnused(node state.NodeState) error {
	if node.Runtime.QMP != "" {
		connection, err := net.DialTimeout("unix", node.Runtime.QMP, 250*time.Millisecond)
		if err == nil {
			_ = connection.Close()
			return fmt.Errorf("node %s runtime socket is still in use: %s", node.Node, node.Runtime.QMP)
		}
	}
	if node.Runtime.PIDFile != "" {
		pid, err := readPIDFile(node.Runtime.PIDFile)
		switch {
		case err == nil:
			if verdict := observeProcess(node, pid); verdict != process.Dead && verdict != process.Foreign {
				return fmt.Errorf("node %s runtime pidfile still refers to live process %d", node.Node, pid)
			}
		case errors.Is(err, os.ErrNotExist):
		default:
			// A 0-byte regular pidfile is a harmless leftover if QEMU exited
			// before writing its PID; any symlink, directory, or malformed
			// artifact must refuse before destroy deletes node disks.
			info, statErr := os.Lstat(node.Runtime.PIDFile)
			if statErr != nil || !info.Mode().IsRegular() || info.Size() != 0 {
				return fmt.Errorf("node %s %w", node.Node, err)
			}
		}
	}
	return nil
}

func cleanupRuntime(node state.NodeState) error {
	if err := checkRuntimeUnused(node); err != nil {
		return err
	}
	paths := []string{node.Runtime.QMP, node.Runtime.PIDFile}
	if node.Invocation.HasTimeChannel() && node.Runtime.QMP != "" {
		socket := qemu.TimeSocket(node.Runtime.QMP)
		if info, e := os.Lstat(socket); e == nil && info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("unexpected time socket artifact: %s", socket)
		}
		paths = append(paths, socket)
	}
	for _, pathname := range paths {
		info, err := os.Lstat(pathname)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("runtime artifact is unsafe: %s", pathname)
		}
		if err := os.Remove(pathname); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(node.Runtime.Directory)
	if errors.Is(err, os.ErrNotExist) {
		return runtimepath.PruneEmptyParents(node.Runtime.Directory, os.Getuid())
	}
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return errors.New("runtime directory contains unexpected artifacts")
	}
	if err := os.Remove(node.Runtime.Directory); err != nil {
		return err
	}
	return runtimepath.PruneEmptyParents(node.Runtime.Directory, os.Getuid())
}

func loadStoppableNodes(store state.Store, names []string) ([]state.NodeState, error) {
	if len(names) == 0 {
		return nil, errors.New("stop requires at least one node")
	}
	result := make([]state.NodeState, 0, len(names))
	seen := make(map[string]struct{})
	for _, name := range names {
		if _, duplicate := seen[name]; duplicate {
			return nil, fmt.Errorf("stop repeats node %s", name)
		}
		seen[name] = struct{}{}
		node, err := store.ReadNode(name)
		if err != nil {
			return nil, err
		}
		switch node.Phase {
		case state.Running:
			if node.Process.PID <= 0 {
				return nil, fmt.Errorf("node %s is recorded running without a process", name)
			}
		case state.Stopping, state.Starting:
			// An interrupted transition: re-drive the stop when the process
			// identity is complete; a dead or identity-less transition is
			// converged by `barn status` first.
			if !completeProcess(node.Process) {
				return nil, failure.WithNext(fmt.Errorf("node %s was interrupted while %s and its process cannot be identified", name, node.Phase), "barn status, then retry")
			}
		case state.Stopped, state.Prepared, state.Destroying:
			if node.Process.PID != 0 {
				return nil, fmt.Errorf("inactive private node %s retains a process identity", name)
			}
		default:
			return nil, fmt.Errorf("node %s phase %s is not stoppable", name, node.Phase)
		}
		result = append(result, node)
	}
	return result, nil
}

func stopRunning(ctx context.Context, config stopConfig) ([]stopOutcome, error) {
	if config.Deployment.Root == "" || config.Lifecycle == nil {
		return nil, errors.New("stop deployment or lifecycle is incomplete")
	}
	config.Concurrency = boundedConcurrency(len(config.Nodes), config.Concurrency)
	if config.GuestTimeout <= 0 {
		config.GuestTimeout = vm.GracefulGuestShutdownTimeout
	}
	if config.CleanupRuntime == nil {
		config.CleanupRuntime = cleanupRuntime
	}
	store := state.Store{Root: config.Deployment.Root}
	var progressMu sync.Mutex
	reportNode := func(name, state, message string, done bool) {
		progressMu.Lock()
		defer progressMu.Unlock()
		config.Progress.Report(activity.Event{
			Phase: "stop", Node: name, Address: config.NodeAddresses[name],
			State: state, Message: message, Done: done,
		})
	}
	for _, name := range config.Nodes {
		reportNode(name, "queued", "waiting to stop", false)
	}
	nodes, err := loadStoppableNodes(store, config.Nodes)
	if err != nil {
		return nil, err
	}
	hasRunning := false
	for index := range nodes {
		switch nodes[index].Phase {
		case state.Running, state.Stopping, state.Starting:
			hasRunning = true
			nodes[index].Phase = state.Stopping
			nodes[index].UpdatedAt = config.now()
		case state.Prepared:
			nodes[index].Phase = state.Stopped
			nodes[index].UpdatedAt = config.now()
		}
	}
	if !hasRunning {
		outcomes := make([]stopOutcome, len(nodes))
		for index, node := range nodes {
			outcomes[index] = stopOutcome{Node: node.Node, Stopped: true}
			reportNode(node.Node, "stopped", "VM already stopped", true)
		}
		return outcomes, nil
	}
	if err := writeNodes(store, nodes); err != nil {
		return nil, err
	}
	outcomes := make([]stopOutcome, len(nodes))
	for index, node := range nodes {
		outcomes[index].Node = node.Node
		if node.Phase == state.Stopped || node.Phase == state.Destroying {
			outcomes[index].Stopped = true
			reportNode(node.Node, "stopped", "VM already stopped", true)
		}
	}
	stoppingIndices := make([]int, 0, len(nodes))
	for index, node := range nodes {
		if node.Phase == state.Stopping {
			stoppingIndices = append(stoppingIndices, index)
		}
	}
	runIndexedWorkers(len(stoppingIndices), config.Concurrency, func(slot int) {
		index := stoppingIndices[slot]
		node := nodes[index]
		var stopErr error
		if config.Immediate {
			reportNode(node.Node, "stopping", "powering off VM", false)
			stopErr = config.Lifecycle.StopImmediate(ctx, node)
		} else {
			reportNode(node.Node, "stopping", "waiting for guest shutdown", false)
			stopErr = config.Lifecycle.Stop(ctx, node, config.GuestTimeout)
		}
		if stopErr != nil {
			outcomes[index].Error = stopErr.Error()
			reportNode(node.Node, "failed", "shutdown failed: "+stopErr.Error(), true)
			return
		}
		reportNode(node.Node, "cleaning", "removing runtime files", false)
		if err := config.CleanupRuntime(node); err != nil {
			outcomes[index].Error = err.Error()
			reportNode(node.Node, "failed", "runtime cleanup failed: "+err.Error(), true)
			return
		}
		node.Phase = state.Stopped
		node.Process = state.ProcessIdentity{}
		node.ResizeIncomplete = false
		node.UpdatedAt = config.now()
		if err := store.WriteNode(node); err != nil {
			outcomes[index].Error = err.Error()
			reportNode(node.Node, "failed", "saving stopped state failed: "+err.Error(), true)
			return
		}
		nodes[index] = node
		outcomes[index].Stopped = true
		reportNode(node.Node, "stopped", "VM stopped", true)
	})
	return outcomes, nil
}
