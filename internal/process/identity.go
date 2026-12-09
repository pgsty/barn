// Package process captures conservative QEMU process identity. QMP remains the
// primary runtime identity; these facts are the fallback and audit record.
package process

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"syscall"

	"github.com/pgsty/barn/internal/qemu"
)

type Identity struct {
	PID        int    `json:"pid"`
	Executable string `json:"executable"`
	Started    string `json:"started"`
	ArgvHash   string `json:"argv_hash"`
}

// LiveProcess pairs a verified birth identity with the NUL-delimited argv
// observed between two identical start-time reads.
type LiveProcess struct {
	Identity Identity
	Argv     []string
}

// ListUserProcesses snapshots readable processes owned by uid, sorted by PID.
// Processes that exit mid-read or whose arguments the kernel withholds are skipped.
func ListUserProcesses(uid int) ([]LiveProcess, error) {
	pids, err := userProcessPIDs(uid)
	if err != nil {
		return nil, err
	}
	seen := make(map[int]struct{}, len(pids))
	unique := make([]int, 0, len(pids))
	for _, pid := range pids {
		if pid <= 0 {
			continue
		}
		if _, exists := seen[pid]; exists {
			continue
		}
		seen[pid] = struct{}{}
		unique = append(unique, pid)
	}
	sort.Ints(unique)
	result := make([]LiveProcess, 0, len(unique))
	for _, pid := range unique {
		started, err := processStarted(pid)
		if err != nil || !numericStartPattern.MatchString(started) {
			continue
		}
		argv, err := processArgv(pid)
		if err != nil || len(argv) == 0 || argv[0] == "" {
			continue
		}
		confirmStarted, err := processStarted(pid)
		if err != nil || confirmStarted != started {
			continue
		}
		result = append(result, LiveProcess{
			Identity: Identity{
				PID:        pid,
				Executable: argv[0],
				Started:    started,
				ArgvHash:   hashArgv(argv),
			},
			Argv: argv,
		})
	}
	return result, nil
}

var numericStartPattern = regexp.MustCompile(`^(?:procstat:[0-9]+|kinfo:[0-9]+\.[0-9]{6})$`)

// ExpectedArgvHash binds one native, NUL-delimited process argv to the exact
// typed invocation Barn persisted before launch; no locale rendering or
// shell parsing is involved.
func ExpectedArgvHash(invocation qemu.Invocation) string {
	parts := make([]string, 0, len(invocation.Args)+1)
	parts = append(parts, invocation.Binary)
	parts = append(parts, invocation.Args...)
	return hashArgv(parts)
}

func hashArgv(argv []string) string {
	var encoded bytes.Buffer
	for _, argument := range argv {
		encoded.WriteString(argument)
		encoded.WriteByte(0)
	}
	digest := sha256.Sum256(encoded.Bytes())
	return hex.EncodeToString(digest[:])
}

// Capture records a locale- and timezone-independent process birth identity.
func Capture(invocation qemu.Invocation, pid int) (Identity, error) {
	if pid <= 0 {
		return Identity{}, errors.New("positive PID is required")
	}
	argv, err := processArgv(pid)
	if err != nil {
		return Identity{}, err
	}
	if len(argv) == 0 || argv[0] == "" {
		return Identity{}, errors.New("process argv is empty")
	}
	executable := argv[0]
	if filepath.Base(executable) != filepath.Base(invocation.Binary) {
		return Identity{}, fmt.Errorf("process executable %q does not match QEMU %q", executable, invocation.Binary)
	}
	argvHash := hashArgv(argv)
	started, err := processStarted(pid)
	if err != nil {
		return Identity{}, err
	}
	if !numericStartPattern.MatchString(started) {
		return Identity{}, errors.New("process start identity is malformed")
	}
	return Identity{PID: pid, Executable: executable, Started: started, ArgvHash: argvHash}, nil
}

func Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = process.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, os.ErrPermission)
}

func MatchesLive(identity Identity, invocation qemu.Invocation) bool {
	if !Alive(identity.PID) || identity.Executable == "" || identity.Started == "" || identity.ArgvHash == "" {
		return false
	}
	if !numericStartPattern.MatchString(identity.Started) {
		return false
	}
	current, err := Capture(invocation, identity.PID)
	return err == nil && current == identity
}

// Verdict is what a recorded QEMU PID proves about the process holding it now.
type Verdict int

const (
	Dead    Verdict = iota // no process holds the PID
	Ours                   // the recorded process: executable, start time, and argv match
	Foreign                // another process reused the PID after a reboot or an exit
	Unknown                // a live process whose identity could not be read
)

// Observe classifies a recorded PID. A different start time or executable
// proves reuse (any PID's start time is readable, even after a reboot); only
// an unreadable live process stays Unknown, and callers keep refusing to act
// on it.
func Observe(identity Identity, invocation qemu.Invocation) Verdict {
	if !Alive(identity.PID) {
		return Dead
	}
	if MatchesLive(identity, invocation) {
		return Ours
	}
	if numericStartPattern.MatchString(identity.Started) {
		if started, err := processStarted(identity.PID); err == nil && started != identity.Started {
			return Foreign
		}
	}
	if argv, err := processArgv(identity.PID); err == nil && len(argv) != 0 && identity.Executable != "" && filepath.Base(argv[0]) != filepath.Base(identity.Executable) {
		return Foreign
	}
	if !Alive(identity.PID) {
		return Dead
	}
	return Unknown
}

func parseDarwinProcArgs(data []byte) ([]string, error) {
	if len(data) < 4 {
		return nil, errors.New("darwin process arguments lack argc")
	}
	argc := int(int32(binary.LittleEndian.Uint32(data[:4])))
	if argc <= 0 || argc > 4096 {
		return nil, errors.New("darwin process argc is invalid")
	}
	data = data[4:]
	executableEnd := bytes.IndexByte(data, 0)
	if executableEnd < 0 {
		return nil, errors.New("darwin process arguments lack executable terminator")
	}
	data = data[executableEnd+1:]
	for len(data) > 0 && data[0] == 0 {
		data = data[1:]
	}
	argv := make([]string, 0, argc)
	for len(argv) < argc {
		end := bytes.IndexByte(data, 0)
		if end < 0 {
			return nil, errors.New("darwin process arguments end before argc")
		}
		argv = append(argv, string(data[:end]))
		data = data[end+1:]
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("darwin process argv has no executable")
	}
	return argv, nil
}
