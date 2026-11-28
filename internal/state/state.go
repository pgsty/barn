// Package state persists the resolved deployment, node runtime intent, and
// transaction journal as strict versioned JSON under the single data root.
package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/naming"
	"github.com/pgsty/barn/internal/network/subnet"
	"github.com/pgsty/barn/internal/qemu"
	"github.com/pgsty/barn/internal/spec"
)

const (
	DeploymentSchema  = 2
	NodeSchema        = 2
	TransactionSchema = 2
)

type Phase string

const (
	Absent     Phase = "absent"
	Preparing  Phase = "preparing"
	Prepared   Phase = "prepared"
	Starting   Phase = "starting"
	Running    Phase = "running"
	Stopping   Phase = "stopping"
	Stopped    Phase = "stopped"
	Destroying Phase = "destroying"
)

func validPhase(phase Phase) bool {
	switch phase {
	case Absent, Preparing, Prepared, Starting, Running, Stopping, Stopped, Destroying:
		return true
	default:
		return false
	}
}

// DeploymentState is the applied desired state of the one global deployment.
type DeploymentState struct {
	Schema      int           `json:"schema"`
	BarnVersion string        `json:"barn_version"`
	SpecHash    string        `json:"spec_hash"`
	Resolved    spec.Resolved `json:"resolved"`
	UpdatedAt   time.Time     `json:"updated_at"`
}

type Image struct {
	Alias       string `json:"alias"`
	Release     string `json:"release"`
	Digest      string `json:"digest"`
	VirtualSize int64  `json:"virtual_size"`
}

type DataDisk struct {
	Name                string `json:"name"`
	Path                string `json:"path"`
	Serial              string `json:"serial"`
	Size                int64  `json:"size"`
	Mount               string `json:"mount"`
	Persistent          bool   `json:"persistent"`
	RequestedFilesystem string `json:"requested_filesystem,omitempty"`
	ActualFilesystem    string `json:"actual_filesystem,omitempty"`
}

type RuntimePaths struct {
	Directory string `json:"directory"`
	QMP       string `json:"qmp"`
	PIDFile   string `json:"pidfile"`
}

type ProcessIdentity struct {
	PID        int    `json:"pid"`
	Executable string `json:"executable"`
	Started    string `json:"started"`
	ArgvHash   string `json:"argv_hash"`
}

// GuestWarning records a limited guest feature while management SSH remains
// usable. It is refreshed by a successful readiness check, including clearing
// old warnings after repair.
type GuestWarning struct {
	Stage  string `json:"stage"`
	Detail string `json:"detail"`
}

type NodeState struct {
	GuestWarnings []GuestWarning `json:"-"`
	Schema        int            `json:"schema"`
	BarnVersion   string         `json:"barn_version"`
	Node          string         `json:"node"`
	VMUUID        string         `json:"vm_uuid"`
	Phase         Phase          `json:"phase"`
	Generation    uint64         `json:"generation"`
	SpecHash      string         `json:"spec_hash"`
	// GuestSpecHash is the hash baked into the guest ready marker. CPU and
	// memory changes and control elections do not rebuild cloud-init, so it can lag
	// SpecHash while the VM remains the same instance.
	GuestSpecHash string          `json:"guest_spec_hash,omitempty"`
	Image         Image           `json:"image"`
	RootDisk      string          `json:"root_disk"`
	DataDisks     []DataDisk      `json:"data_disks,omitempty"`
	Seed          string          `json:"seed"`
	NVRAM         string          `json:"nvram,omitempty"`
	SSHPort       uint16          `json:"ssh_port"`
	Forwards      []qemu.Forward  `json:"forwards"`
	Runtime       RuntimePaths    `json:"runtime"`
	Invocation    qemu.Invocation `json:"invocation"`
	// PendingInvocation is the next boot invocation after an online resize.
	// Invocation stays bound to the currently running QEMU process until it is
	// stopped, otherwise process identity checks would reject a healthy VM.
	PendingInvocation qemu.Invocation `json:"pending_invocation,omitempty"`
	// ResizeIncomplete is persisted before hotplugging. Until commit or a
	// verified stop, live resources may differ from the applied specification.
	ResizeIncomplete bool            `json:"resize_incomplete,omitempty"`
	RootResize       *RootResize     `json:"root_resize,omitempty"`
	Process          ProcessIdentity `json:"process"`
	CreatedAt        time.Time       `json:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
}

type Action struct {
	Name     string `json:"name"`
	Resource string `json:"resource,omitempty"`
}

type Transaction struct {
	Schema      int       `json:"schema"`
	BarnVersion string    `json:"barn_version"`
	OperationID string    `json:"operation_id"`
	Node        string    `json:"node"`
	From        Phase     `json:"from"`
	To          Phase     `json:"to"`
	Completed   []Action  `json:"completed,omitempty"`
	StartedAt   time.Time `json:"started_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Store reads and writes the deployment documents under one data root.
type Store struct {
	Root string
}

// EnsureRoot creates the data root itself (0700) when absent.
func (s Store) EnsureRoot() error {
	if s.Root == "" || !filepath.IsAbs(s.Root) {
		return errors.New("state store root must be absolute")
	}
	return fsutil.EnsurePrivateDir(s.Root, 0o700)
}

// NodeDir returns <root>/nodes/<name> after validating the node name.
func (s Store) NodeDir(name string) (string, error) {
	if !naming.ValidNodeName(name) {
		return "", fmt.Errorf("invalid node name %q", name)
	}
	return filepath.Join(s.Root, "nodes", name), nil
}

// EnsureNodeDir creates <root>/nodes/<name> (0700) and its parent.
func (s Store) EnsureNodeDir(name string) (string, error) {
	directory, err := s.NodeDir(name)
	if err != nil {
		return "", err
	}
	if err := s.EnsureRoot(); err != nil {
		return "", err
	}
	if err := fsutil.EnsurePrivateDir(filepath.Dir(directory), 0o700); err != nil {
		return "", err
	}
	if err := fsutil.EnsurePrivateDir(directory, 0o700); err != nil {
		return "", err
	}
	return directory, nil
}

func strictRead(path string, destination any) error {
	return fsutil.ReadStrictJSON(path, 0, destination)
}

func writeJSON(path string, value any) error {
	return fsutil.WriteJSONAtomic(path, value, 0o600)
}

func (s Store) deploymentPath() string { return filepath.Join(s.Root, "state.json") }

// AllocatorLockPath returns the shared lock path coordinating deployment node
// allocation with image cache pruning and damaged-cache recovery.
func AllocatorLockPath(root string) string { return filepath.Join(root, "locks", "allocator.lock") }

func (s Store) nodePath(name, filename string) (string, error) {
	directory, err := s.NodeDir(name)
	if err != nil {
		return "", err
	}
	return filepath.Join(directory, filename), nil
}

// ErrInvalidDeploymentNetwork reports a deployment state whose network mode is
// not Barn's private fixed-IP network.
var ErrInvalidDeploymentNetwork = failure.New(failure.Conflict, errors.New("deployment state must use a private network"))

func validateDeployment(value DeploymentState) error {
	if value.Schema != DeploymentSchema {
		return fmt.Errorf("unsupported deployment state schema %d", value.Schema)
	}
	if value.BarnVersion == "" || value.SpecHash == "" || value.UpdatedAt.IsZero() {
		return errors.New("deployment state version/hash/time is invalid")
	}
	actualHash, err := spec.Hash(value.Resolved)
	if err != nil {
		return err
	}
	if actualHash != value.SpecHash {
		return errors.New("deployment resolved spec hash mismatch")
	}
	if value.Resolved.Network != "private" {
		return ErrInvalidDeploymentNetwork
	}
	if value.Resolved.Private == nil {
		return errors.New("deployment state lacks its network settings")
	}
	layout, err := subnet.Parse(value.Resolved.Private.CIDR)
	if err != nil || value.Resolved.Private.HostAddress != layout.HostAddress() || value.Resolved.Private.DHCPEnd != layout.DHCPEnd() {
		return errors.New("deployment state has invalid network settings")
	}
	for _, node := range value.Resolved.Nodes {
		if !layout.IsStatic(node.Address) {
			return fmt.Errorf("private deployment state node %s address is outside the static pool", node.Name)
		}
	}
	return nil
}

func (s Store) WriteDeployment(value DeploymentState) error {
	if err := validateDeployment(value); err != nil {
		return err
	}
	if err := s.EnsureRoot(); err != nil {
		return err
	}
	return writeJSON(s.deploymentPath(), value)
}

func (s Store) ReadDeployment() (DeploymentState, error) {
	var value DeploymentState
	if err := strictRead(s.deploymentPath(), &value); err != nil {
		return DeploymentState{}, err
	}
	if err := validateDeployment(value); err != nil {
		return DeploymentState{}, err
	}
	return value, nil
}

// ListNodes returns the sorted node directory names recorded under <root>/nodes.
// Returns an empty slice when the nodes directory does not yet exist.
func (s Store) ListNodes() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(s.Root, "nodes"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names, nil
}

// DeleteDeployment removes the root state.json after verifying it is an owned
// regular non-symlink file, and syncs the parent directory.
func (s Store) DeleteDeployment() error {
	path := s.deploymentPath()
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("deployment state path is unsafe: %s", path)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("deployment state path is not owned by the current user: %s", path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return fsutil.SyncDir(s.Root)
}

func validateNode(value NodeState, expectedNode string) error {
	if value.Schema != NodeSchema {
		return fmt.Errorf("unsupported node state schema %d", value.Schema)
	}
	if value.BarnVersion == "" || value.Node != expectedNode || value.VMUUID == "" || !validPhase(value.Phase) || value.Generation == 0 || value.SpecHash == "" || value.CreatedAt.IsZero() || value.UpdatedAt.IsZero() {
		return errors.New("node state version, identity, phase, generation, hash, or time is invalid")
	}
	if value.RootResize != nil {
		if err := value.RootResize.Validate(); err != nil {
			return err
		}
	}
	for _, disk := range value.DataDisks {
		requested := disk.RequestedFilesystem
		if requested != "" && !spec.ValidFilesystem(requested) {
			return fmt.Errorf("data disk %s has invalid requested filesystem %q", disk.Name, requested)
		}
		actual := disk.ActualFilesystem
		if actual != "" && !spec.ValidFormattedFilesystem(actual) {
			return fmt.Errorf("data disk %s has invalid actual filesystem %q", disk.Name, actual)
		}
	}
	return nil
}

func (s Store) WriteNode(value NodeState) error {
	if err := validateNode(value, value.Node); err != nil {
		return err
	}
	if _, err := s.EnsureNodeDir(value.Node); err != nil {
		return err
	}
	path, err := s.nodePath(value.Node, "state.json")
	if err != nil {
		return err
	}
	return writeJSON(path, value)
}

func (s Store) ReadNode(name string) (NodeState, error) {
	path, err := s.nodePath(name, "state.json")
	if err != nil {
		return NodeState{}, err
	}
	var value NodeState
	if err := strictRead(path, &value); err != nil {
		return NodeState{}, err
	}
	if err := validateNode(value, name); err != nil {
		return NodeState{}, err
	}
	value.GuestWarnings = s.readGuestWarnings(value)
	return value, nil
}

func validateTransaction(value Transaction) error {
	if value.Schema != TransactionSchema || value.BarnVersion == "" || value.OperationID == "" || value.Node == "" || !validPhase(value.From) || !validPhase(value.To) || value.StartedAt.IsZero() || value.UpdatedAt.IsZero() {
		return errors.New("transaction schema, version, or fields are invalid")
	}
	return nil
}

func (s Store) ReadTransaction(name string) (Transaction, error) {
	path, err := s.nodePath(name, "transaction.json")
	if err != nil {
		return Transaction{}, err
	}
	var value Transaction
	if err := strictRead(path, &value); err != nil {
		return Transaction{}, err
	}
	if err := validateTransaction(value); err != nil {
		return Transaction{}, err
	}
	return value, nil
}
