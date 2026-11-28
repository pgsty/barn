package linuxvm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pgsty/barn/internal/process"
	"github.com/pgsty/barn/internal/qmp"
	"github.com/pgsty/barn/internal/runtimepath"
	"github.com/pgsty/barn/internal/state"
)

// nodeObservation is one liveness verdict about a node's recorded runtime.
type nodeObservation struct {
	Node      string `json:"node"`
	Live      bool   `json:"live"`
	Authority string `json:"authority"`
	Evidence  string `json:"evidence"`
}

// runtimeAuditor proves whether a node's recorded runtime is live or dead.
// Ambiguity is an error, never a guess.
type runtimeAuditor func(context.Context, state.NodeState) (nodeObservation, error)

func completeProcess(value state.ProcessIdentity) bool {
	return value.PID > 0 && value.Executable != "" && value.Started != "" && value.ArgvHash != ""
}

func processIdentity(value state.ProcessIdentity) process.Identity {
	return process.Identity{PID: value.PID, Executable: value.Executable, Started: value.Started, ArgvHash: value.ArgvHash}
}

func recordProcess(value process.Identity) state.ProcessIdentity {
	return state.ProcessIdentity{PID: value.PID, Executable: value.Executable, Started: value.Started, ArgvHash: value.ArgvHash}
}

// readPIDFile reads a bounded, regular non-symlink pidfile containing one positive PID.
func readPIDFile(path string) (int, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 32 {
		return 0, fmt.Errorf("pidfile is unsafe: %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("pidfile is malformed: %s", path)
	}
	return pid, nil
}

// observeProcess classifies whatever holds pid now against the node's
// recorded QEMU. Any other PID (a pidfile's) has no recorded start time, so
// only a non-QEMU executable proves it foreign.
func observeProcess(node state.NodeState, pid int) process.Verdict {
	if pid != node.Process.PID {
		return process.Observe(process.Identity{PID: pid, Executable: node.Invocation.Binary}, node.Invocation)
	}
	return process.Observe(processIdentity(node.Process), node.Invocation)
}

func captureRuntimeProcess(node state.NodeState) (process.Identity, error) {
	if err := runtimepath.Validate(node.Runtime.Directory, node.Node, os.Getuid()); err != nil {
		return process.Identity{}, err
	}
	if node.Runtime.QMP != filepath.Join(node.Runtime.Directory, "qmp.sock") || node.Runtime.PIDFile != filepath.Join(node.Runtime.Directory, "qemu.pid") {
		return process.Identity{}, errors.New("runtime process paths do not match the node directory")
	}
	pid, err := readPIDFile(node.Runtime.PIDFile)
	if err != nil {
		return process.Identity{}, errors.New("runtime pidfile is missing or unsafe")
	}
	if !process.Alive(pid) {
		return process.Identity{}, errors.New("runtime pidfile does not identify a live process")
	}
	identity, err := process.Capture(node.Invocation, pid)
	if err != nil {
		return process.Identity{}, err
	}
	if identity.ArgvHash != process.ExpectedArgvHash(node.Invocation) {
		return process.Identity{}, errors.New("runtime process command does not match the persisted invocation")
	}
	second, err := process.Capture(node.Invocation, pid)
	if err != nil || second != identity {
		return process.Identity{}, errors.New("runtime process identity changed during capture")
	}
	return identity, nil
}

// runtimeIdentityAuditor audits by authority order: matching QMP name+UUID,
// then the full process identity tuple, then the pidfile. A live-but-unproven
// runtime is an error.
func runtimeIdentityAuditor(timeout time.Duration) runtimeAuditor {
	if timeout <= 0 {
		timeout = time.Second
	}
	return func(ctx context.Context, node state.NodeState) (nodeObservation, error) {
		if node.Runtime.QMP == "" {
			return nodeObservation{Node: node.Node, Authority: "dead", Evidence: "node has no runtime paths"}, nil
		}
		qmpExists := false
		if info, err := os.Lstat(node.Runtime.QMP); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeSocket == 0 {
				return nodeObservation{}, fmt.Errorf("node %s QMP path is not an owned Unix socket", node.Node)
			}
			qmpExists = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return nodeObservation{}, err
		}
		if qmpExists {
			client := &qmp.Client{Timeout: timeout}
			actualName, nameErr := client.QueryName(ctx, node.Runtime.QMP)
			if nameErr == nil {
				actualUUID, uuidErr := client.QueryUUID(ctx, node.Runtime.QMP)
				if uuidErr != nil {
					return nodeObservation{}, fmt.Errorf("node %s QMP name responded but UUID failed: %w", node.Node, uuidErr)
				}
				if actualName.Name != node.Node || !strings.EqualFold(actualUUID.UUID, node.VMUUID) {
					return nodeObservation{}, fmt.Errorf("node %s QMP identity mismatch: name=%q uuid=%q", node.Node, actualName.Name, actualUUID.UUID)
				}
				return nodeObservation{Node: node.Node, Live: true, Authority: "qmp", Evidence: "matching QMP name and VM UUID"}, nil
			}
		}
		if completeProcess(node.Process) && process.MatchesLive(processIdentity(node.Process), node.Invocation) {
			return nodeObservation{Node: node.Node, Live: true, Authority: "process", Evidence: "matching executable, start time, and argv identity"}, nil
		}
		processEvidence := "recorded process identity is dead"
		if node.Process.PID > 0 {
			switch observeProcess(node, node.Process.PID) {
			case process.Unknown, process.Ours:
				return nodeObservation{}, fmt.Errorf("node %s recorded PID %d is alive but its identity cannot be verified", node.Node, node.Process.PID)
			case process.Foreign:
				processEvidence = fmt.Sprintf("recorded PID %d now belongs to another process", node.Process.PID)
			}
		}
		pidEvidence := "pidfile absent"
		if pid, err := readPIDFile(node.Runtime.PIDFile); err == nil {
			switch observeProcess(node, pid) {
			case process.Dead:
				pidEvidence = fmt.Sprintf("pidfile PID %d is dead", pid)
			case process.Foreign:
				pidEvidence = fmt.Sprintf("pidfile PID %d now belongs to another process", pid)
			default:
				return nodeObservation{}, fmt.Errorf("node %s pidfile references unverified live PID %d", node.Node, pid)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nodeObservation{}, fmt.Errorf("node %s %w", node.Node, err)
		}
		qmpEvidence := "QMP socket absent"
		if qmpExists {
			qmpEvidence = "QMP socket stale/unresponsive"
		}
		return nodeObservation{Node: node.Node, Authority: "dead", Evidence: qmpEvidence + "; " + pidEvidence + "; " + processEvidence}, nil
	}
}
