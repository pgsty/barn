// Package macvm manages Barn's macOS guest machines on Apple Silicon.
// It never reads the Linux inventory or Linux VM state.
package macvm

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/lock"
)

const (
	// SchemaVersion describes config.json and each machine's state.json.
	SchemaVersion = 2
	// imageSchemaVersion describes installer and base metadata, unchanged
	// since the first layout so prepared bases remain reusable.
	imageSchemaVersion = 1

	DefaultCPU               = 4
	DefaultMemoryBytes int64 = 8 << 30
	DefaultDiskBytes   int64 = 100 << 30
	DefaultMachine           = "mac1"

	minimumCPU               = 2
	minimumMemoryBytes int64 = 4 << 30
	minimumDiskBytes   int64 = 32 << 30
)

// Config holds installation-wide state. Each machine owns everything else.
type Config struct {
	SchemaVersion  int    `json:"schema_version"`
	InstallationID string `json:"installation_id"`
	DefaultBaseID  string `json:"default_base_id,omitempty"`
	// SSHConfigOff records ssh-config --remove: lifecycle commands leave
	// ~/.ssh alone until ssh-config --install.
	SSHConfigOff bool      `json:"ssh_config_off,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

// MachineNetwork is the private network the runner creates for one machine:
// the host takes the gateway and the guest MAC receives the reserved address.
type MachineNetwork struct {
	Subnet  string `json:"subnet"`
	Gateway string `json:"gateway"`
	Address string `json:"address"`
}

// Share is one host directory shown in the guest under
// /Volumes/My Shared Files/<name>.
type Share struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readonly,omitempty"`
}

// Machine is the durable record of one macOS guest. State records the latest
// completed or pending lifecycle stage; Initialized becomes true only after
// SSH and sudo readiness succeeded once.
type Machine struct {
	SchemaVersion   int            `json:"schema_version"`
	Name            string         `json:"name"`
	InstanceID      string         `json:"instance_id"`
	BaseID          string         `json:"base_id"`
	State           string         `json:"state"`
	User            string         `json:"user"`
	Initialized     bool           `json:"initialized"`
	CPU             int            `json:"cpu"`
	MemoryBytes     int64          `json:"memory_bytes"`
	DiskBytes       int64          `json:"disk_bytes"`
	MAC             string         `json:"mac"`
	Network         MachineNetwork `json:"network"`
	Shares          []Share        `json:"shares,omitempty"`
	Clipboard       bool           `json:"clipboard"`
	Version         string         `json:"version,omitempty"`
	Build           string         `json:"build,omitempty"`
	ObservedVersion string         `json:"observed_version,omitempty"`
	ObservedBuild   string         `json:"observed_build,omitempty"`
	CreatedAt       time.Time      `json:"created_at"`
	UpdatedAt       time.Time      `json:"updated_at,omitempty"`
	LastError       string         `json:"last_error,omitempty"`
}

// HostKeyAlias pins the guest SSH host key to the instance, not its address.
func (m *Machine) HostKeyAlias() string { return "barn-mac-" + strings.ToLower(m.InstanceID) }

var namePattern = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,30}[a-z0-9])?$`)

// ValidName accepts short lowercase names usable as directory, host and SSH
// alias components: a letter first, then letters, digits or inner hyphens.
func ValidName(name string) bool { return namePattern.MatchString(name) }

func invalidName(name string) error {
	return failure.New(failure.Usage, fmt.Errorf("invalid machine name %q: use lowercase letters, digits and inner hyphens, starting with a letter (at most 32 characters)", name))
}

// Store construction and reads never create directories. Root always names
// the mac directory, not BARN_HOME itself.
type Store struct{ Root string }

func NewStore(barnHome string) (*Store, error) {
	if barnHome == "" {
		return nil, errors.New("barn home must be specified")
	}
	// Resolve aliases only through BARN_HOME. Barn-owned paths below it must
	// still be real directories/files, checked by noSymlinks and Store.Path.
	absolute, err := fsutil.CanonicalPath(barnHome)
	if err != nil {
		return nil, err
	}
	s := &Store{Root: filepath.Join(absolute, "mac")}
	if err := noSymlinks(s.Root); err != nil {
		return nil, err
	}
	return s, nil
}

func NewInstanceID() (string, error) { return identity.NewUUID() }

func safeID(value string) bool {
	if value == "" || len(value) > 180 || value == "." || value == ".." {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// Path refuses lexical traversal and symlink components, including the root.
// Files are private to the invoking user; this is not a defence against a
// malicious process running as that same user swapping paths concurrently.
func (s *Store) Path(parts ...string) (string, error) {
	if s.Root == "" || !filepath.IsAbs(s.Root) {
		return "", errors.New("mac store root must be absolute")
	}
	for _, part := range parts {
		if part == "" || filepath.IsAbs(part) {
			return "", errors.New("mac path components must be nonempty and relative")
		}
		for _, component := range strings.Split(filepath.ToSlash(part), "/") {
			if component == ".." || component == "." || component == "" {
				return "", errors.New("mac path traversal is not permitted")
			}
		}
	}
	path := filepath.Join(append([]string{s.Root}, parts...)...)
	if path != s.Root {
		within, err := fsutil.IsWithin(s.Root, path)
		if err != nil || !within {
			return "", errors.New("mac path escapes data root")
		}
	}
	if err := noSymlinks(path); err != nil {
		return "", err
	}
	return path, nil
}

func noSymlinks(path string) error {
	return fsutil.NoSymlinks(path)
}

func (s *Store) mkdir(parts ...string) (string, error) {
	path, err := s.Path(parts...)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return "", err
	}
	return path, nil
}

func (s *Store) lockPath() (string, error) { return s.Path("runtime", "state.lock") }

func (s *Store) checkLock(held *lock.File) error {
	path, err := s.lockPath()
	if err != nil {
		return err
	}
	return held.ValidateExclusive(path)
}

func readJSON(path string, target any) error {
	return fsutil.ReadStrictJSON(path, 1<<20, target)
}

func writeJSON(path string, value any) error {
	return fsutil.WriteJSONAtomic(path, value, 0o600)
}

// schemaOf reads and validates the metadata header before a strict decode.
func schemaOf(path string) (int, error) {
	data, _, err := fsutil.ReadBoundedRegular(path, 1<<20)
	if err != nil {
		return 0, err
	}
	var header struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}
	return header.SchemaVersion, nil
}

func (c *Config) Validate() error {
	if c.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported mac config schema %d", c.SchemaVersion)
	}
	if !identity.ValidUUID(c.InstallationID) {
		return errors.New("invalid mac installation UUID")
	}
	if c.DefaultBaseID != "" && !safeID(c.DefaultBaseID) {
		return errors.New("invalid default base ID")
	}
	return nil
}

func NewConfig() (*Config, error) {
	id, err := NewInstanceID()
	if err != nil {
		return nil, err
	}
	return &Config{SchemaVersion: SchemaVersion, InstallationID: id, CreatedAt: time.Now().UTC()}, nil
}

// LoadConfig returns os.ErrNotExist before the first setup.
func (s *Store) LoadConfig() (*Config, error) {
	path, err := s.Path("config.json")
	if err != nil {
		return nil, err
	}
	schema, err := schemaOf(path)
	if err != nil {
		return nil, err
	}
	if schema != SchemaVersion {
		return nil, fmt.Errorf("unsupported mac metadata schema %d; expected %d", schema, SchemaVersion)
	}
	var c Config
	if err := readJSON(path, &c); err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *Store) SaveConfig(held *lock.File, c *Config) error {
	if err := s.checkLock(held); err != nil {
		return err
	}
	if c == nil {
		return errors.New("mac config is nil")
	}
	if err := c.Validate(); err != nil {
		return err
	}
	if old, err := s.LoadConfig(); err == nil {
		if c.InstallationID != old.InstallationID {
			return errors.New("mac installation identity cannot be changed in place")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if c.DefaultBaseID != "" {
		base, err := s.LoadBase(c.DefaultBaseID)
		if err != nil {
			return err
		}
		if base.State != "ready" {
			return errors.New("only a ready base can become the default")
		}
	}
	if _, err := s.mkdir(); err != nil {
		return err
	}
	path, err := s.Path("config.json")
	if err != nil {
		return err
	}
	return writeJSON(path, c)
}

// MachinePath names a machine's private directory.
func (s *Store) MachinePath(name string) (string, error) {
	if !ValidName(name) {
		return "", invalidName(name)
	}
	return s.Path("slots", name)
}

func (s *Store) machineFile(name, file string) (string, error) {
	if !ValidName(name) {
		return "", invalidName(name)
	}
	return s.Path("slots", name, file)
}

// LoadMachine returns os.ErrNotExist for an unknown machine. A directory that
// holds files but no state is refused, never treated as a fresh machine.
func (s *Store) LoadMachine(name string) (*Machine, error) {
	recovered, err := s.recoverRecreate(name)
	if err != nil {
		return nil, err
	}
	if recovered != nil {
		return recovered, nil
	}
	if err := s.cleanupDeletedMachines(); err != nil {
		return nil, err
	}
	return s.loadMachine(name)
}

func (s *Store) loadMachine(name string) (*Machine, error) {
	path, err := s.machineFile(name, "state.json")
	if err != nil {
		return nil, err
	}
	schema, err := schemaOf(path)
	if errors.Is(err, os.ErrNotExist) {
		entries, dirErr := os.ReadDir(filepath.Dir(path))
		if dirErr != nil && !errors.Is(dirErr, os.ErrNotExist) {
			return nil, dirErr
		}
		// Creation writes the password first, through a dot-named temporary
		// file; that alone is not a machine.
		for _, entry := range entries {
			if entry.Name() != "password" && !strings.HasPrefix(entry.Name(), ".") {
				return nil, failure.New(failure.Conflict, fmt.Errorf("%s has files but no state; its directory was preserved for recovery: %s: %w", name, filepath.Dir(path), errStateless)).
					Then("barn mac destroy " + name)
			}
		}
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	if schema != SchemaVersion {
		return nil, fmt.Errorf("unsupported mac metadata schema %d; expected %d", schema, SchemaVersion)
	}
	var machine Machine
	if err := readJSON(path, &machine); err != nil {
		return nil, err
	}
	if err := validateMachine(&machine); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if machine.Name != name {
		return nil, errors.New("machine name does not match its directory")
	}
	return &machine, nil
}

const deletingMachinePrefix = ".deleting-"

// removeSlotDirectory removes a non-symlink machine slot directory after
// proving no live runner holds its runner.lock. When skipBusy is true, an
// active runner is left intact and (false, nil) is returned.
func removeSlotDirectory(path, label string, skipBusy bool) (removed bool, returnErr error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%s is unsafe: %s", label, path)
	}
	lockPath := filepath.Join(path, "runner.lock")
	if _, lockErr := os.Lstat(lockPath); lockErr == nil {
		proof, acquireErr := lock.TryAcquire(lockPath, false)
		if errors.Is(acquireErr, lock.ErrBusy) {
			if skipBusy {
				return false, nil
			}
			return false, fmt.Errorf("%s runner is still active", filepath.Base(path))
		}
		if acquireErr != nil {
			return false, acquireErr
		}
		defer func() {
			returnErr = lock.JoinRelease(returnErr, proof, label+" runner lock")
		}()
	} else if !errors.Is(lockErr, os.ErrNotExist) {
		return false, lockErr
	}
	if err := os.RemoveAll(path); err != nil {
		return false, err
	}
	return true, nil
}

// cleanupDeletedMachines finishes a machine removal whose process died after
// renaming the slot away from its public name. A live runner keeps its lock in
// the renamed directory, so recovery never removes files from an active VM.
func (s *Store) cleanupDeletedMachines() error {
	slots, err := s.Path("slots")
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(slots)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), deletingMachinePrefix) || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := strings.TrimPrefix(entry.Name(), deletingMachinePrefix)
		if !ValidName(name) {
			continue
		}
		path := filepath.Join(slots, entry.Name())
		if _, err := removeSlotDirectory(path, "deleting machine slot", true); err != nil {
			return err
		}
	}
	return fsutil.SyncDir(slots)
}

func validateMachine(m *Machine) error {
	if m.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported machine schema %d", m.SchemaVersion)
	}
	if !ValidName(m.Name) {
		return invalidName(m.Name)
	}
	if !identity.ValidUUID(m.InstanceID) || !safeID(m.BaseID) {
		return errors.New("invalid instance UUID or base ID")
	}
	if !ValidUsername(m.User) {
		return errors.New("guest user must be an ordinary valid administrator username")
	}
	switch m.State {
	case "prepared", "starting", "running", "ready", "stopping", "stopped", "failed":
	default:
		return fmt.Errorf("invalid machine state %q", m.State)
	}
	if m.State == "ready" && !m.Initialized {
		return errors.New("a ready machine must have completed initialization")
	}
	if m.CPU < minimumCPU || m.MemoryBytes < minimumMemoryBytes || m.DiskBytes < minimumDiskBytes {
		return errors.New("resources are below the supported macOS minimum")
	}
	if !validMAC(m.MAC) {
		return errors.New("network MAC must be a locally administered unicast address")
	}
	if err := m.Network.Validate(); err != nil {
		return err
	}
	return validateShares(m.Shares)
}

func (s *Store) SaveMachine(held *lock.File, m *Machine) error {
	if m == nil {
		return errors.New("machine is nil")
	}
	if err := validateMachine(m); err != nil {
		return err
	}
	// Only the shared lock may create an instance reference. A machine
	// operation may update its own record without blocking image preparation.
	shared := s.checkLock(held) == nil
	if !shared {
		path, err := s.Path("runtime", m.Name+".operation.lock")
		if err != nil {
			return err
		}
		if err := held.ValidateExclusive(path); err != nil {
			return err
		}
	}
	// Use the recovery-free reader here. A caller holding the shared state
	// lock may be in the middle of a durable recreate journal, in which case
	// the public slot is intentionally absent until this write creates it.
	if old, err := s.loadMachine(m.Name); err == nil {
		if old.InstanceID != m.InstanceID || old.BaseID != m.BaseID {
			return errors.New("instance identity and base are immutable; recreate the machine to replace them")
		}
	} else if !shared {
		return fmt.Errorf("a machine operation cannot create an instance reference: %w", err)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	base, err := s.LoadBase(m.BaseID)
	if err != nil {
		return err
	}
	if base.State != "ready" {
		return errors.New("a machine must reference a ready base")
	}
	if _, err := s.mkdir("slots", m.Name); err != nil {
		return err
	}
	path, err := s.machineFile(m.Name, "state.json")
	if err != nil {
		return err
	}
	m.UpdatedAt = time.Now().UTC()
	return writeJSON(path, m)
}

// errStateless marks a machine directory that lost its state record, such as
// one left by an interrupted deletion. Only destroy acts on it.
var errStateless = errors.New("no machine record")

// ListMachines returns every machine sorted by name. Unknown directory names
// are ignored; an unreadable machine is an error so status never hides it.
func (s *Store) ListMachines() ([]Machine, error) { return s.listMachines(false) }

// usableMachines skips directories without a state record, which cannot run
// and must not block commands for the other machines.
func (s *Store) usableMachines() ([]Machine, error) { return s.listMachines(true) }

func (s *Store) listMachines(skipStateless bool) ([]Machine, error) {
	root, err := s.Path("slots")
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return []Machine{}, nil
	}
	if err != nil {
		return nil, err
	}
	// BeginRecreate moves the public slot aside. Its logical name must
	// remain discoverable for recovery and subnet reservation until commit.
	names := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := strings.TrimPrefix(entry.Name(), recreateBackupPrefix)
		if ValidName(name) {
			names[name] = struct{}{}
		}
	}
	machines := make([]Machine, 0, len(names))
	for name := range names {
		machine, err := s.LoadMachine(name)
		if errors.Is(err, os.ErrNotExist) || skipStateless && errors.Is(err, errStateless) {
			continue
		}
		if err != nil {
			return nil, err
		}
		machines = append(machines, *machine)
	}
	sort.Slice(machines, func(i, j int) bool { return machines[i].Name < machines[j].Name })
	return machines, nil
}

// DeleteMachine removes one machine's directory. Callers first prove the
// runner stopped. Shared images stay in place.
func (s *Store) DeleteMachine(held *lock.File, name string) error {
	if err := s.checkLock(held); err != nil {
		return err
	}
	path, err := s.MachinePath(name)
	if err != nil {
		return err
	}
	parent := filepath.Dir(path)
	trash := filepath.Join(parent, deletingMachinePrefix+name)
	if _, err := os.Lstat(trash); err == nil {
		if err := s.cleanupDeletedMachines(); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(path, trash); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := fsutil.SyncDir(parent); err != nil {
		return err
	}
	if err := os.RemoveAll(trash); err != nil {
		return err
	}
	if _, err := os.Stat(parent); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return fsutil.SyncDir(parent)
}

// DefaultMachine picks the machine a command without a name acts on: the only
// machine, or mac1. With several machines and no mac1, the caller must choose.
func (s *Store) DefaultMachine() (string, error) {
	machines, err := s.usableMachines()
	if err != nil {
		return "", err
	}
	switch len(machines) {
	case 0:
		return DefaultMachine, nil
	case 1:
		return machines[0].Name, nil
	}
	names := make([]string, 0, len(machines))
	for _, machine := range machines {
		if machine.Name == DefaultMachine {
			return DefaultMachine, nil
		}
		names = append(names, machine.Name)
	}
	return "", failure.New(failure.Usage, fmt.Errorf("choose a machine: %s", strings.Join(names, ", ")))
}
