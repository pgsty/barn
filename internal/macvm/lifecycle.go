package macvm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/lock"
)

// Up creates the machine when needed, starts it and waits for SSH. It never
// changes an existing machine: create-time options that differ are refused.
func (m *Manager) Up(ctx context.Context, name string, options UpOptions) (outcome Outcome, retErr error) {
	m.queueNodes([]string{name})
	reporter := m
	m = m.nodeProgress(name)
	defer func() { reporter.finishNode(name, outcome, retErr) }()
	if err := m.requireRunner(ctx); err != nil {
		return outcome, err
	}
	operation, err := m.acquireOperation(ctx, name, "mac up "+name)
	if err != nil {
		return outcome, err
	}
	defer func() { retErr = lock.JoinRelease(retErr, operation, "mac up") }()
	machine, err := m.Store.LoadMachine(name)
	action := "started"
	switch {
	case errors.Is(err, os.ErrNotExist):
		// Refuse before creating anything when the new machine could not run.
		if err := m.checkVMLimit(ctx, name); err != nil {
			return outcome, err
		}
		machine, err = m.create(ctx, operation, name, options.CreateOptions)
		action = "created"
	case err == nil:
		err = checkExistingOptions(machine, options.CreateOptions)
	}
	if err != nil {
		return outcome, err
	}
	return m.startLocked(ctx, operation, machine, options.StartOptions, action)
}

// create writes a new machine: base, network, identity, password and overlay.
// A failed overlay clone leaves a prepared record that the next up resumes.
func (m *Manager) create(ctx context.Context, operation *lock.File, name string, options CreateOptions) (*Machine, error) {
	if options.User != "" && !ValidUsername(options.User) {
		return nil, failure.New(failure.Usage, fmt.Errorf("invalid macOS administrator username %q", options.User))
	}
	if err := validateShares(options.Shares); err != nil {
		return nil, failure.New(failure.Usage, err)
	}
	for _, share := range options.Shares {
		if err := checkShareSource(share); err != nil {
			return nil, err
		}
	}
	cpu, memory := DefaultCPU, DefaultMemoryBytes
	if options.CPU != 0 {
		cpu = options.CPU
	}
	if options.MemoryBytes != 0 {
		memory = options.MemoryBytes
	}
	if err := m.checkHostResources(ctx, cpu, memory); err != nil {
		return nil, err
	}
	// A bad or taken --subnet fails before a long macOS preparation; the
	// network is allocated again under the state lock below.
	requested := options.Subnet
	if requested == "auto" {
		requested = ""
	}
	if _, err := m.allocateNetwork(ctx, requested, name); err != nil {
		return nil, err
	}
	held, err := m.acquireState(ctx, "mac up "+name)
	if err != nil {
		return nil, err
	}
	machine, err := func() (*Machine, error) {
		config, err := m.ensureConfig(held)
		if err != nil {
			return nil, err
		}
		setup := options.Setup
		setup.DiskBytes = options.DiskBytes
		base, err := m.setupLocked(ctx, held, config, setup)
		if err != nil {
			return nil, err
		}
		network, err := m.allocateNetwork(ctx, requested, name)
		if err != nil {
			return nil, err
		}
		mac, err := newMAC()
		if err != nil {
			return nil, err
		}
		id, err := NewInstanceID()
		if err != nil {
			return nil, err
		}
		user := options.User
		if user == "" {
			user = DefaultUsername()
		}
		clipboard := true
		if options.Clipboard != nil {
			clipboard = *options.Clipboard
		}
		machine := &Machine{SchemaVersion: SchemaVersion, Name: name, InstanceID: id, BaseID: base.ID, State: "prepared", User: user,
			CPU: cpu, MemoryBytes: memory, DiskBytes: base.DiskBytes, MAC: mac, Network: network, Shares: options.Shares,
			Clipboard: clipboard, Version: base.Version, Build: base.Build, CreatedAt: time.Now().UTC()}
		// The password exists before the record, so a machine never lacks it.
		password, err := NewPassword()
		if err != nil {
			return nil, err
		}
		if err := m.Store.SavePassword(name, password); err != nil {
			return nil, err
		}
		if err := m.Store.SaveMachine(held, machine); err != nil {
			return nil, err
		}
		return machine, nil
	}()
	if releaseErr := held.Release(); releaseErr != nil {
		err = errors.Join(err, releaseErr)
	}
	if err != nil {
		return nil, err
	}
	m.report("prepare", "Creating %s from macOS %s (%s)", name, machine.Version, machine.Build)
	if err := m.cloneMachine(ctx, machine); err != nil {
		machine.State, machine.LastError = "failed", err.Error()
		return nil, errors.Join(err, m.Store.SaveMachine(operation, machine))
	}
	return machine, nil
}

// cloneMachine creates the overlay disk, auxiliary storage and a fresh machine
// identifier from the base. A partial clone of a never-booted machine is
// discarded; a machine that ever booted is never re-cloned.
func (m *Manager) cloneMachine(ctx context.Context, machine *Machine) error {
	dir, err := m.Store.MachinePath(machine.Name)
	if err != nil {
		return err
	}
	files := []string{"disk.asif", "machine-id.bin", "auxiliary-storage.bin"}
	count := 0
	for _, name := range files {
		if _, err = os.Stat(filepath.Join(dir, name)); err == nil {
			count++
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if count == len(files) {
		return nil
	}
	if _, err = os.Stat(filepath.Join(dir, "boot-requested")); err == nil || machine.Initialized {
		return failure.New(failure.Integrity, fmt.Errorf("%s booted before but its disk or identity files are missing; its directory was preserved for recovery: %s", machine.Name, dir)).Because("mac_machine_damaged")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if count > 0 {
		held, err := lock.TryAcquire(filepath.Join(dir, "runner.lock"), false)
		if err != nil {
			return err
		}
		for _, name := range files {
			if err = os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return errors.Join(err, held.Release())
			}
		}
		if err = held.Release(); err != nil {
			return err
		}
	}
	base, err := m.Store.BasePath(machine.BaseID)
	if err != nil {
		return err
	}
	return m.Runner.Call(ctx, nil, nil, "clone", "--base", base, "--slot", dir)
}

// runInput is the runner's one line of stdin. It carries the first-boot
// password, so it never appears in arguments, logs or progress.
type runInput struct {
	Name      string        `json:"name"`
	Subtitle  string        `json:"subtitle,omitempty"`
	Provision *runProvision `json:"provision,omitempty"`
	Shares    []Share       `json:"shares,omitempty"`
	Guest     *runGuest     `json:"guest,omitempty"`
	Clipboard bool          `json:"clipboard,omitempty"`
	Window    bool          `json:"window,omitempty"`
}

type runProvision struct {
	Username string `json:"username"`
	Password string `json:"password"`
	FullName string `json:"full_name"`
}

// runGuest lets the runner reach the guest over pinned SSH for clipboard
// sharing and the desktop Restart command. SSH is the argv up to and
// including user@host; the runner appends only fixed guest commands.
type runGuest struct {
	SSH        []string `json:"ssh"`
	KnownHosts string   `json:"known_hosts"`
}

func (m *Manager) startLocked(ctx context.Context, operation *lock.File, machine *Machine, options StartOptions, action string) (outcome Outcome, retErr error) {
	m.Report.Report(activity.Event{Phase: "guest-ready", Address: machine.Network.Address, State: "starting", Message: "starting VM"})
	defer func() {
		if retErr != nil && !errors.Is(retErr, errReadinessStopped) && ctx.Err() == nil {
			machine.LastError = retErr.Error()
			_ = m.Store.SaveMachine(operation, machine)
		}
	}()
	password := ""
	if !machine.Initialized {
		if err := m.cloneMachine(ctx, machine); err != nil {
			return outcome, err
		}
		var err error
		if password, err = m.Store.Password(machine.Name); err != nil {
			return outcome, err
		}
	} else if !options.NoWait && !options.Recovery {
		if err := m.checkSSHMaterial(machine); err != nil {
			return outcome, err
		}
	}
	launch, err := m.shouldLaunch(ctx, machine)
	if err != nil {
		return outcome, err
	}
	window := options.Window || options.Recovery
	if launch {
		if err := m.launch(ctx, operation, machine, password, options.Recovery, window); err != nil {
			return outcome, err
		}
	} else {
		if options.Recovery {
			return outcome, failure.New(failure.Conflict, fmt.Errorf("%s is running; recoveryOS needs a fresh boot", machine.Name)).Then("barn mac stop " + machine.Name)
		}
		if action == "started" {
			action = "running"
		}
		if window {
			if err := m.showWindow(ctx, machine); err != nil {
				return outcome, err
			}
		}
	}
	if machine.State != "ready" || launch {
		machine.State = "running"
		if err := m.Store.SaveMachine(operation, machine); err != nil {
			return outcome, err
		}
	}
	if options.NoWait || options.Recovery {
		outcome = outcomeOf(machine, action)
		outcome.Window = window
		return outcome, nil
	}
	observation, err := m.waitForSSH(ctx, operation, machine, password)
	if err != nil {
		return outcome, err
	}
	machine.Initialized, machine.State, machine.LastError = true, "ready", ""
	machine.ObservedVersion, machine.ObservedBuild = observation.Version, observation.Build
	if err := m.Store.SaveMachine(operation, machine); err != nil {
		return outcome, err
	}
	outcome = outcomeOf(machine, action)
	outcome.Window = window
	if warning := m.refreshSSHConfig(); warning != "" {
		outcome.Warnings = append(outcome.Warnings, warning)
	}
	return outcome, nil
}

// launch starts a detached runner for a machine proven stopped.
func (m *Manager) launch(ctx context.Context, operation *lock.File, machine *Machine, password string, recovery, window bool) error {
	if err := m.checkVMLimit(ctx, machine.Name); err != nil {
		return err
	}
	if err := m.checkNetworkFree(ctx, machine); err != nil {
		return err
	}
	for _, share := range machine.Shares {
		if err := checkShareSource(share); err != nil {
			return failure.WithNext(err, fmt.Sprintf("barn mac configure %s --unshare %s", machine.Name, share.Name))
		}
	}
	basePath, err := m.Store.BasePath(machine.BaseID)
	if err != nil {
		return err
	}
	dir, err := m.Store.MachinePath(machine.Name)
	if err != nil {
		return err
	}
	socket, err := m.socket(machine.Name, true)
	if err != nil {
		return err
	}
	args := []string{"run", "--base", basePath, "--slot", dir, "--socket", socket, "--instance", machine.InstanceID,
		"--mac", machine.MAC, "--gateway", machine.Network.Gateway, "--address", machine.Network.Address,
		"--cpu", strconv.Itoa(machine.CPU), "--memory", strconv.FormatInt(machine.MemoryBytes, 10)}
	if recovery {
		args = append(args, "--recovery")
	}
	connection, err := m.connection(machine)
	if err != nil {
		return err
	}
	version := machine.Version
	if machine.ObservedVersion != "" {
		version = machine.ObservedVersion
	}
	input := runInput{Name: machine.Name, Subtitle: fmt.Sprintf("macOS %s · %s@%s", version, machine.User, machine.Network.Address),
		Shares: machine.Shares, Clipboard: machine.Clipboard, Window: window,
		Guest: &runGuest{SSH: append([]string{SSHPath}, connection.OpenSSHArgs(false)...), KnownHosts: connection.KnownHosts}}
	if !machine.Initialized {
		input.Provision = &runProvision{Username: machine.User, Password: password, FullName: machine.User}
	}
	machine.State = "starting"
	if err := m.Store.SaveMachine(operation, machine); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "boot-requested"), []byte(machine.InstanceID+"\n"), 0o600); err != nil {
		return err
	}
	m.report("guest-ready", "Starting %s", machine.Name)
	_, err = m.Runner.Launch(ctx, args, input, filepath.Join(dir, "runner.log"), socket, machine.InstanceID)
	return err
}

func (m *Manager) showWindow(ctx context.Context, machine *Machine) error {
	socket, err := m.socket(machine.Name, false)
	if err != nil {
		return err
	}
	if _, err := m.Runner.RPC(ctx, socket, machine.InstanceID, "open", false); err != nil {
		return fmt.Errorf("cannot show the %s desktop: %w", machine.Name, err)
	}
	return nil
}

// Start boots existing, initialized machines. Several machines start
// concurrently; each result is reported in the order requested.
func (m *Manager) Start(ctx context.Context, names []string, options StartOptions) (Outcomes, error) {
	m.queueNodes(names)
	if err := m.requireRunner(ctx); err != nil {
		for _, name := range names {
			m.finishNode(name, Outcome{}, err)
		}
		return Outcomes{}, err
	}
	return m.each(ctx, names, func(ctx context.Context, name string) (Outcome, error) {
		child := m.nodeProgress(name)
		outcome, err := child.startOne(ctx, name, options)
		m.finishNode(name, outcome, err)
		return outcome, err
	})
}

func (m *Manager) startOne(ctx context.Context, name string, options StartOptions) (outcome Outcome, retErr error) {
	operation, err := m.acquireOperation(ctx, name, "mac start "+name)
	if err != nil {
		return outcome, err
	}
	defer func() { retErr = lock.JoinRelease(retErr, operation, "mac start") }()
	machine, err := m.Machine(name)
	if err != nil {
		return outcome, err
	}
	if !machine.Initialized && !options.Recovery {
		return outcome, failure.New(failure.Conflict, fmt.Errorf("%s has not finished its first boot", name)).Because("mac_not_initialized").Then("barn mac up " + name)
	}
	return m.startLocked(ctx, operation, machine, options, "started")
}

// stopGrace bounds a normal shutdown before the VM is powered off.
var stopGrace = 2 * time.Minute

// Stop shuts machines down normally, powering off one that does not finish
// within two minutes. force powers off at once.
func (m *Manager) Stop(ctx context.Context, names []string, force bool) (Outcomes, error) {
	m.queueNodes(names)
	if err := m.requireRunner(ctx); err != nil {
		for _, name := range names {
			m.finishNode(name, Outcome{}, err)
		}
		return Outcomes{}, err
	}
	return m.each(ctx, names, func(ctx context.Context, name string) (Outcome, error) {
		child := m.nodeProgress(name)
		outcome, err := child.stopOne(ctx, name, force)
		m.finishNode(name, outcome, err)
		return outcome, err
	})
}

func (m *Manager) stopOne(ctx context.Context, name string, force bool) (outcome Outcome, retErr error) {
	held, err := m.acquireStopOperation(ctx, name, "mac stop "+name)
	if err != nil {
		return outcome, err
	}
	defer func() { retErr = lock.JoinRelease(retErr, held, "mac stop") }()
	machine, err := m.Machine(name)
	if err != nil {
		return outcome, err
	}
	stopped, forced, err := m.stopRuntime(ctx, machine, force)
	if err != nil {
		return outcome, err
	}
	machine.State = "stopped"
	if !machine.Initialized {
		machine.State = "prepared"
	}
	if err := m.Store.SaveMachine(held, machine); err != nil {
		return outcome, err
	}
	action := "already_stopped"
	switch {
	case stopped && force:
		action = "powered_off"
	case stopped:
		action = "stopped"
	}
	outcome = outcomeOf(machine, action)
	outcome.Forced = forced
	return outcome, nil
}

// stopRuntime returns whether a running VM was stopped and whether it had to
// be powered off. Success always means the runner lock proved the stop.
func (m *Manager) stopRuntime(ctx context.Context, machine *Machine, force bool) (stopped, forced bool, err error) {
	return m.stopRuntimeWith(ctx, machine, force, m.shutdownGuestSSH)
}

func (m *Manager) stopRuntimeWith(ctx context.Context, machine *Machine, force bool, shutdown func(context.Context, *Machine) error) (stopped, forced bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	if _, err := m.status(ctx, machine); err != nil {
		// The runner owns an exclusive lock for its lifetime. Prove it is free
		// before treating an unavailable socket as a stopped VM.
		if err := m.proveStopped(machine); err != nil {
			return false, false, fmt.Errorf("the %s runner is not responding, so a stop cannot be confirmed: %w", machine.Name, err)
		}
		return false, false, ctx.Err()
	}
	socket, err := m.socket(machine.Name, false)
	if err != nil {
		return false, false, err
	}
	if !force {
		m.report("stop", "Shutting down %s", machine.Name)
		var shutdownErr error
		if machine.Initialized {
			shutdownErr = shutdown(ctx, machine)
			if err := ctx.Err(); err != nil {
				return false, false, err
			}
		}
		if !machine.Initialized || shutdownErr != nil {
			if _, err := m.Runner.RPC(ctx, socket, machine.InstanceID, "stop", false); err != nil {
				// Neither macOS nor the VM took the request; still power off
				// after the grace period, as a normal stop promises.
				reason := strings.ReplaceAll(errors.Join(shutdownErr, err).Error(), "\n", "; ")
				m.report("stop", "%s did not accept a normal shutdown (%s); waiting %s before powering it off", machine.Name, reason, stopGrace)
			}
		}
		done, err := m.waitStopped(ctx, machine, stopGrace)
		if err != nil || done {
			return done, false, err
		}
		m.report("stop", "%s did not shut down within %s; powering it off", machine.Name, stopGrace)
	}
	if _, err := m.Runner.RPC(ctx, socket, machine.InstanceID, "stop", true); err != nil {
		// The VM may have finished stopping between the checks.
		if done, waitErr := m.waitStopped(ctx, machine, 5*time.Second); waitErr == nil && done {
			return true, !force, nil
		}
		return false, false, err
	}
	done, err := m.waitStopped(ctx, machine, 30*time.Second)
	if err == nil && !done {
		err = fmt.Errorf("%s did not power off within 30 seconds; inspect barn mac logs %s", machine.Name, machine.Name)
	}
	return done, true, err
}

// waitStopped polls until the runner exits and its lock proves the stop.
func (m *Manager) waitStopped(ctx context.Context, machine *Machine, limit time.Duration) (bool, error) {
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		status, err := m.status(ctx, machine)
		if err != nil || status.State == "stopped" {
			lockErr := m.proveStopped(machine)
			if lockErr == nil {
				return true, nil
			}
			if !errors.Is(lockErr, lock.ErrBusy) {
				return false, lockErr
			}
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-deadline.C:
			return false, nil
		case <-ticker.C:
		}
	}
}

// Restart stops a machine normally and starts it again, so configuration
// changes take effect.
func (m *Manager) Restart(ctx context.Context, name string, options StartOptions) (outcome Outcome, retErr error) {
	m.queueNodes([]string{name})
	reporter := m
	m = m.nodeProgress(name)
	defer func() { reporter.finishNode(name, outcome, retErr) }()
	if err := m.requireRunner(ctx); err != nil {
		return Outcome{}, err
	}
	machine, err := m.Machine(name)
	if err != nil {
		return Outcome{}, err
	}
	if !machine.Initialized {
		return Outcome{}, failure.New(failure.Conflict, fmt.Errorf("%s has not finished its first boot", name)).Because("mac_not_initialized").Then("barn mac up " + name)
	}
	stopped, err := m.stopOne(ctx, name, false)
	if err != nil {
		return Outcome{}, err
	}
	outcome, err = m.startOne(ctx, name, options)
	if err == nil {
		outcome.Action, outcome.Forced = "restarted", stopped.Forced
	}
	return outcome, err
}

// Open shows the desktop, starting an initialized machine first when needed.
func (m *Manager) Open(ctx context.Context, name string) (outcome Outcome, retErr error) {
	if err := m.requireRunner(ctx); err != nil {
		return outcome, err
	}
	machine, err := m.Machine(name)
	if err != nil {
		return outcome, err
	}
	if status, err := m.status(ctx, machine); err == nil && status.State == "running" {
		if err := m.showWindow(ctx, machine); err != nil {
			return outcome, err
		}
		outcome = outcomeOf(machine, "opened")
		outcome.State, outcome.Window = "running", true
		return outcome, nil
	}
	if !machine.Initialized {
		return outcome, failure.New(failure.Conflict, fmt.Errorf("%s has not finished its first boot", name)).Because("mac_not_initialized").Then("barn mac up " + name + " --open")
	}
	outcome, err = m.startOne(ctx, name, StartOptions{NoWait: true, Window: true})
	if err == nil {
		outcome.Action = "opened"
	}
	return outcome, err
}
