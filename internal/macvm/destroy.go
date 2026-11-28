package macvm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/lock"
)

// Destroy powers machines off and removes their directories. Shared images
// and other machines are untouched.
func (m *Manager) Destroy(ctx context.Context, names []string) (Outcomes, error) {
	m.queueNodes(names)
	if err := m.requireRunner(ctx); err != nil {
		for _, name := range names {
			m.finishNode(name, Outcome{}, err)
		}
		return Outcomes{}, err
	}
	report := Outcomes{Machines: []Outcome{}}
	var errs []error
	for _, name := range names {
		child := m.nodeProgress(name)
		outcome, err := child.destroyOne(ctx, name)
		m.finishNode(name, outcome, err)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		report.Machines = append(report.Machines, outcome)
	}
	if warning := m.refreshSSHConfig(); warning != "" && len(report.Machines) > 0 {
		report.Machines[len(report.Machines)-1].Warnings = append(report.Machines[len(report.Machines)-1].Warnings, warning)
	}
	err := errors.Join(errs...)
	if err != nil && len(report.Machines) > 0 {
		err = failure.New(failure.Partial, err)
	}
	return report, err
}

func (m *Manager) destroyOne(ctx context.Context, name string) (outcome Outcome, retErr error) {
	operation, err := m.acquireStopOperation(ctx, name, "mac destroy "+name)
	if err != nil {
		return outcome, err
	}
	defer func() { retErr = lock.JoinRelease(retErr, operation, "mac destroy") }()
	machine, err := m.Store.LoadMachine(name)
	if errors.Is(err, os.ErrNotExist) {
		return Outcome{Name: name, Action: "absent", State: "absent"}, nil
	}
	if errors.Is(err, errStateless) {
		// Without a record no runner can have started it; the runner lock
		// taken during removal proves that none holds its files.
		held, err := m.acquireState(ctx, "mac destroy "+name)
		if err != nil {
			return outcome, err
		}
		defer func() { retErr = lock.JoinRelease(retErr, held, "mac destroy") }()
		if err := m.removeMachineFiles(held, &Machine{Name: name}); err != nil {
			return outcome, err
		}
		return Outcome{Name: name, Action: "destroyed", State: "absent"}, nil
	}
	if err != nil {
		return outcome, err
	}
	if _, _, err := m.stopRuntime(ctx, machine, true); err != nil {
		return outcome, err
	}
	held, err := m.acquireState(ctx, "mac destroy "+name)
	if err != nil {
		return outcome, err
	}
	defer func() { retErr = lock.JoinRelease(retErr, held, "mac destroy") }()
	if err := m.removeMachineFiles(held, machine); err != nil {
		return outcome, err
	}
	return Outcome{Name: name, Action: "destroyed", State: "absent", Address: machine.Network.Address}, nil
}

// removeMachineFiles deletes a stopped machine's directory while holding its
// runner lock, so no runner can start on the files being removed.
func (m *Manager) removeMachineFiles(held *lock.File, machine *Machine) (retErr error) {
	dir, err := m.Store.MachinePath(machine.Name)
	if err != nil {
		return err
	}
	proof, err := lock.TryAcquire(filepath.Join(dir, "runner.lock"), false)
	if err != nil {
		return fmt.Errorf("%s became active before removal: %w", machine.Name, err)
	}
	defer func() { retErr = lock.JoinRelease(retErr, proof, "stopped machine removal") }()
	return m.Store.DeleteMachine(held, machine.Name)
}

// RecreateOptions choose the base and the first boot of the new instance.
type RecreateOptions struct {
	Update bool
	StartOptions
}

// Recreate replaces a machine with a fresh instance of the same name,
// settings, network and account. Update selects the current default base.
func (m *Manager) Recreate(ctx context.Context, name string, options RecreateOptions) (outcome Outcome, retErr error) {
	m.queueNodes([]string{name})
	reporter := m
	m = m.nodeProgress(name)
	defer func() { reporter.finishNode(name, outcome, retErr) }()
	if err := m.requireRunner(ctx); err != nil {
		return outcome, err
	}
	operation, err := m.acquireStopOperation(ctx, name, "mac recreate "+name)
	if err != nil {
		return outcome, err
	}
	defer func() { retErr = lock.JoinRelease(retErr, operation, "mac recreate") }()
	old, err := m.Machine(name)
	if err != nil {
		return outcome, err
	}
	base, err := m.Store.LoadBase(old.BaseID)
	if options.Update {
		base, err = m.updatedBase(old)
	}
	if err != nil {
		return outcome, err
	}
	if err := m.validateBase(base); err != nil {
		return outcome, fmt.Errorf("cannot recreate %s: %w", name, err)
	}
	// Check what the new instance needs before anything is erased.
	for _, share := range old.Shares {
		if err := checkShareSource(share); err != nil {
			return outcome, err
		}
	}
	// Recreate replaces the old machine, so its name is excluded from the
	// running-machine count. Check the host limit before powering it off; a
	// resource refusal must leave the existing guest running and recoverable.
	if err := m.checkVMLimit(ctx, name); err != nil {
		return outcome, err
	}
	if _, _, err := m.stopRuntime(ctx, old, true); err != nil {
		return outcome, err
	}
	if err := m.checkNetworkFree(ctx, old); err != nil {
		return outcome, err
	}
	held, err := m.acquireState(ctx, "mac recreate "+name)
	if err != nil {
		return outcome, err
	}
	var machine *Machine
	beginErr := m.Store.BeginRecreate(held, old)
	if beginErr == nil {
		id, newErr := NewInstanceID()
		if newErr == nil {
			candidate := *old
			candidate.InstanceID, candidate.BaseID, candidate.State, candidate.Initialized = id, base.ID, "prepared", false
			candidate.DiskBytes, candidate.Version, candidate.Build = base.DiskBytes, base.Version, base.Build
			candidate.ObservedVersion, candidate.ObservedBuild, candidate.LastError = "", "", ""
			candidate.CreatedAt = time.Now().UTC()
			var password string
			password, newErr = NewPassword()
			if newErr == nil {
				newErr = m.Store.SavePassword(name, password)
			}
			if newErr == nil {
				newErr = m.Store.SaveMachine(held, &candidate)
			}
			if newErr == nil {
				machine = &candidate
			}
		}
		err = newErr
	}
	if beginErr != nil || err != nil {
		restoreErr := m.Store.RestoreRecreate(held, name)
		releaseErr := held.Release()
		return outcome, errors.Join(beginErr, err, restoreErr, releaseErr)
	}
	if err := m.cloneMachine(ctx, machine); err != nil {
		restoreErr := m.Store.RestoreRecreate(held, name)
		releaseErr := held.Release()
		return outcome, errors.Join(err, restoreErr, releaseErr)
	}
	if err := m.Store.FinalizeRecreate(held, name); err != nil {
		releaseErr := held.Release()
		return outcome, errors.Join(err, releaseErr)
	}
	if err := held.Release(); err != nil {
		return outcome, err
	}
	outcome, err = m.startLocked(ctx, operation, machine, options.StartOptions, "recreated")
	return outcome, err
}

// updatedBase is the default base's macOS at the machine's own disk capacity,
// which recreate keeps; another capacity needs its base prepared first.
func (m *Manager) updatedBase(machine *Machine) (*BaseImage, error) {
	config, err := m.Store.LoadConfig()
	if err != nil {
		return nil, err
	}
	if config.DefaultBaseID == "" {
		return nil, failure.New(failure.Conflict, errors.New("no prepared default base")).Then("barn mac image update")
	}
	base, err := m.Store.LoadBase(config.DefaultBaseID)
	if err != nil || base.DiskBytes == machine.DiskBytes {
		return base, err
	}
	if ready := m.readyBaseFor(base.Build, machine.DiskBytes); ready != nil {
		return ready, nil
	}
	return nil, failure.New(failure.Conflict, fmt.Errorf("%s has a %d GiB disk, but macOS %s (%s) is prepared only at %d GiB", machine.Name, machine.DiskBytes>>30, base.Version, base.Build, base.DiskBytes>>30)).
		Then(fmt.Sprintf("barn mac setup --disk %dG, then barn mac recreate %s --update", machine.DiskBytes>>30, machine.Name))
}
