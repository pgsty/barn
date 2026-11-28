package macvm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/lock"
)

// HostVMLimit is Apple's limit on concurrently running macOS guests per host,
// shared with every other virtualization tool and with macOS installation.
const HostVMLimit = 2

// Manager runs Mac machine operations for one Store. The CLI supplies the
// progress, confirmation and privilege hooks; nil hooks are silent defaults.
type Manager struct {
	Store  *Store
	Runner Runner
	// Report receives progress events. Nil discards them.
	Report activity.Reporter
	// SSHHome selects the home whose ~/.ssh holds the Mac SSH fragment. Empty
	// uses the current user's home.
	SSHHome string

	hostRoutes func(context.Context) ([]DarwinRoute, error)
	hostLimits func(context.Context) (int, int64, error)
	protocolOK bool
}

// Status is the whole Mac environment as ls reports it.
type Status struct {
	SchemaVersion int           `json:"schema_version"`
	Root          string        `json:"root"`
	Prepared      bool          `json:"prepared"`
	Base          *ImageRef     `json:"base,omitempty"`
	Machines      []MachineView `json:"machines"`
	Running       int           `json:"running"`
	Limit         int           `json:"limit"`
}

// Outcome is what a lifecycle command reports for one machine.
type Outcome struct {
	Name     string   `json:"name"`
	Action   string   `json:"action"`
	State    string   `json:"state"`
	Ready    bool     `json:"ready"`
	Address  string   `json:"address,omitempty"`
	User     string   `json:"user,omitempty"`
	Version  string   `json:"version,omitempty"`
	Build    string   `json:"build,omitempty"`
	Forced   bool     `json:"forced,omitempty"`
	Window   bool     `json:"window,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// Outcomes wraps commands that accept several machines.
type Outcomes struct {
	Machines []Outcome `json:"machines"`
}

func outcomeOf(machine *Machine, action string) Outcome {
	state := machine.State
	if state == "ready" {
		state = "running"
	}
	version, build := machine.Version, machine.Build
	if machine.ObservedBuild != "" {
		version, build = machine.ObservedVersion, machine.ObservedBuild
	}
	return Outcome{Name: machine.Name, Action: action, State: state, Ready: machine.State == "ready", Address: machine.Network.Address, User: machine.User, Version: version, Build: build}
}

// CreateOptions apply only when up creates a machine. Each is refused for an
// existing machine whose configuration differs, so nothing is silently ignored.
type CreateOptions struct {
	User        string
	CPU         int
	MemoryBytes int64
	DiskBytes   int64
	Shares      []Share
	Clipboard   *bool
	Subnet      string
	Setup       SetupOptions
}

// StartOptions control one boot.
type StartOptions struct {
	NoWait   bool
	Recovery bool
	// Window shows the desktop as soon as the VM runs.
	Window bool
}

type UpOptions struct {
	CreateOptions
	StartOptions
}

func (m *Manager) report(phase, format string, args ...any) {
	m.Report.Report(activity.Event{Phase: phase, Message: fmt.Sprintf(format, args...)})
}

func (m *Manager) requireRunner(ctx context.Context) error {
	if err := HostSupported(); err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		return failure.New(failure.Usage, errors.New("run barn mac as your normal macOS login user, not as root")).Because("mac_root")
	}
	if m.Runner.Binary == "" {
		binary, err := FindRunner()
		if err != nil {
			return err
		}
		m.Runner.Binary = binary
	}
	if m.Runner.Progress == nil {
		m.Runner.Progress = NewProgressWriter(m.Report)
	}
	if !m.protocolOK {
		if err := m.Runner.CheckProtocol(ctx); err != nil {
			return err
		}
		m.protocolOK = true
	}
	return nil
}

func (m *Manager) socket(name string, create bool) (string, error) {
	dir, err := RuntimeDir(m.Store.Root, create)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name+".sock"), nil
}

func (m *Manager) ensureConfig(held *lock.File) (*Config, error) {
	config, err := m.Store.LoadConfig()
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return config, err
	}
	config, err = NewConfig()
	if err != nil {
		return nil, err
	}
	return config, m.Store.SaveConfig(held, config)
}

// List reports every machine without creating, downloading or starting
// anything. Runtime and SSH checks run concurrently.
func (m *Manager) List(ctx context.Context, probeSSH bool) (Status, error) {
	result := Status{SchemaVersion: SchemaVersion, Root: m.Store.Root, Machines: []MachineView{}, Limit: HostVMLimit}
	config, err := m.Store.LoadConfig()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	if config != nil && config.DefaultBaseID != "" {
		if base, err := m.Store.LoadBase(config.DefaultBaseID); err == nil && base.State == "ready" {
			result.Prepared = true
			result.Base = &ImageRef{Version: base.Version, Build: base.Build, BaseID: base.ID}
		}
	}
	machines, err := m.Store.ListMachines()
	if err != nil {
		return result, err
	}
	for i := range machines {
		view := newMachineView(&machines[i])
		if path, err := m.Store.machineFile(machines[i].Name, "disk.asif"); err == nil {
			if _, allocated, err := regularFileUsage(path); err == nil {
				view.Disk.AllocatedBytes = &allocated
			}
		}
		result.Machines = append(result.Machines, view)
	}
	var pending sync.WaitGroup
	for i := range result.Machines {
		pending.Add(1)
		go func(view *MachineView) {
			defer pending.Done()
			m.inspectRuntime(ctx, view, probeSSH)
		}(&result.Machines[i])
	}
	pending.Wait()
	for _, view := range result.Machines {
		if view.State == "running" || view.State == "starting" || view.State == "stopping" {
			result.Running++
		}
	}
	return result, nil
}

// Machine loads one machine, naming how to create it when absent.
func (m *Manager) Machine(name string) (*Machine, error) {
	machine, err := m.Store.LoadMachine(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, failure.New(failure.Conflict, fmt.Errorf("no Mac machine named %s", name)).Because("mac_machine_absent").Then("barn mac up " + name)
	}
	return machine, err
}

// each runs one operation per machine concurrently and joins the failures.
func (m *Manager) each(ctx context.Context, names []string, run func(context.Context, string) (Outcome, error)) (Outcomes, error) {
	results := make([]Outcome, len(names))
	errs := make([]error, len(names))
	var pending sync.WaitGroup
	for i, name := range names {
		pending.Add(1)
		go func(i int, name string) {
			defer pending.Done()
			results[i], errs[i] = run(ctx, name)
			if errs[i] != nil && len(names) > 1 {
				errs[i] = fmt.Errorf("%s: %w", name, errs[i])
			}
		}(i, name)
	}
	pending.Wait()
	report := Outcomes{Machines: []Outcome{}}
	for i := range names {
		if errs[i] == nil {
			report.Machines = append(report.Machines, results[i])
		}
	}
	err := errors.Join(errs...)
	if err != nil && len(report.Machines) > 0 {
		err = failure.New(failure.Partial, err)
	}
	return report, err
}

// checkVMLimit names this store's running machines when Apple's limit would
// refuse another boot. Guests of other tools still count; the runner reports
// that case itself.
func (m *Manager) checkVMLimit(ctx context.Context, starting string) error {
	machines, err := m.Store.usableMachines()
	if err != nil {
		return err
	}
	var running []string
	for i := range machines {
		if machines[i].Name == starting {
			continue
		}
		if status, err := m.status(ctx, &machines[i]); err == nil && status.State != "stopped" {
			running = append(running, machines[i].Name)
		}
	}
	if len(running) < HostVMLimit {
		return nil
	}
	return failure.New(failure.Resource, fmt.Errorf("%s are running; macOS allows %d macOS virtual machines at a time", strings.Join(running, " and "), HostVMLimit)).
		Because("mac_vm_limit").Then("barn mac stop " + running[len(running)-1])
}

// validateBase checks a base's small metadata and required files before a
// machine is replaced. The runner still validates the actual disk format.
func (m *Manager) validateBase(base *BaseImage) error {
	if base.State != "ready" {
		return fmt.Errorf("base %s is %s, not ready", base.ID, base.State)
	}
	for _, name := range []string{"disk.asif", "hardware-model.bin", "auxiliary-storage.bin", "machine-id.bin", "base.json"} {
		path, err := m.Store.Path("images", "base", base.ID, name)
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("base %s is incomplete: %w", base.ID, err)
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("base %s requires a nonempty regular %s", base.ID, name)
		}
		if name == "base.json" {
			var metadata map[string]any
			if err := readJSON(path, &metadata); err != nil {
				return err
			}
			ready, readyOK := metadata["ready"].(bool)
			firstBoot, firstBootOK := metadata["first_boot"].(bool)
			if !readyOK || !ready || !firstBootOK || firstBoot {
				return fmt.Errorf("base %s is not a completed, unbooted restore", base.ID)
			}
		}
	}
	return nil
}

// Password returns the guest login password saved at creation.
func (m *Manager) Password(name string) (string, error) {
	if _, err := m.Machine(name); err != nil {
		return "", err
	}
	return m.Store.Password(name)
}

// Connection returns the OpenSSH parameters for a running, initialized guest.
func (m *Manager) Connection(ctx context.Context, name string) (Connection, error) {
	machine, err := m.Machine(name)
	if err != nil {
		return Connection{}, err
	}
	if !machine.Initialized {
		return Connection{}, failure.New(failure.Conflict, fmt.Errorf("%s has not finished its first boot", name)).Because("mac_not_initialized").Then("barn mac up " + name)
	}
	if err := m.checkSSHMaterial(machine); err != nil {
		return Connection{}, err
	}
	status, err := m.status(ctx, machine)
	if err != nil || status.State != "running" {
		return Connection{}, failure.New(failure.Conflict, fmt.Errorf("%s is not running", name)).Because("mac_not_running").Then("barn mac start " + name)
	}
	return m.connection(machine)
}
