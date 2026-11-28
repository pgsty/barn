package macvm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/execx"
	"github.com/pgsty/barn/internal/failure"
)

type DoctorCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
	Next   string `json:"next,omitempty"`
}

type DoctorReport struct {
	OK     bool          `json:"ok"`
	Checks []DoctorCheck `json:"checks"`
}

func (report *DoctorReport) add(name string, err error, detail string) {
	check := DoctorCheck{Name: name, OK: err == nil, Detail: detail}
	if err != nil {
		report.OK = false
		check.Detail = err.Error()
		_, _, check.Next = failure.Classify(err)
	}
	report.Checks = append(report.Checks, check)
}

// setupDiskRequirement estimates the largest additional space the next
// default setup may need. A ready base needs no restore space, a cached
// installer needs only the restore workspace, and an interrupted download
// needs the remaining installer bytes plus that workspace.
func (m *Manager) setupDiskRequirement(config *Config) (int64, string, error) {
	if config != nil && config.DefaultBaseID != "" {
		if base, err := m.Store.LoadBase(config.DefaultBaseID); err == nil && base.State == "ready" && m.validateBase(base) == nil {
			return 0, "a verified base is ready; no restore space is required", nil
		}
	} else if base := m.readyBaseFor(DefaultIPSW().Build, DefaultDiskBytes); base != nil {
		return 0, "a verified default base is ready; no restore space is required", nil
	}

	spec := DefaultIPSW()
	images, err := m.Store.ImageList()
	if err != nil {
		return 0, "", err
	}
	for _, image := range images {
		if image.Kind == "installer" && image.ID == spec.Build && image.State == "ready" && image.SizeBytes == spec.SizeBytes {
			return macRestoreBytes, fmt.Sprintf("a cached installer is available; restore needs about %.1f GiB", float64(macRestoreBytes)/(1<<30)), nil
		}
	}
	resume, err := m.Store.PartialBytes(spec)
	if err != nil {
		return 0, "", err
	}
	needed := spec.SizeBytes - resume + macRestoreBytes
	return needed, fmt.Sprintf("no reusable base or installer; setup may need about %.1f GiB", float64(needed)/(1<<30)), nil
}

// Doctor checks the host, the Mac component, the data and every machine. It
// changes nothing and starts nothing.
func (m *Manager) Doctor(ctx context.Context) DoctorReport {
	report := DoctorReport{OK: true, Checks: []DoctorCheck{}}
	checking := func(name, message string) {
		m.Report.Report(activity.Event{Phase: "doctor", Item: name, State: "checking", Message: message})
	}
	add := func(name string, err error, detail string) {
		report.add(name, err, detail)
		check := report.Checks[len(report.Checks)-1]
		state := "ok"
		if !check.OK {
			state = "failed"
		}
		m.Report.Report(activity.Event{Phase: "doctor", Item: name, State: state, Message: check.Detail, Done: true})
	}
	checking("host", "checking host and Mac component")
	if err := m.requireRunner(ctx); err != nil {
		add("host", err, "")
		return report
	}
	add("host", nil, "Mac host and component protocol ready")
	checking("component", "verifying Mac component signature")
	res, err := (execx.OSRunner{Timeout: 15 * time.Second, OutputLimit: 64 << 10}).Run(ctx, "/usr/bin/codesign", "--verify", "--strict", m.Runner.Binary)
	if err != nil {
		detail := strings.TrimSpace(strings.TrimSpace(string(res.Stdout)) + " " + strings.TrimSpace(string(res.Stderr)))
		err = fmt.Errorf("the Mac component signature did not verify: %w: %s", err, detail)
	}
	add("component", err, m.Runner.Binary)
	checking("virtualization", "checking Virtualization.framework")
	var probe map[string]any
	err = m.Runner.Call(ctx, nil, &probe, "probe")
	if err == nil && probe["virtualization_supported"] != true {
		err = errors.New("this Mac cannot run virtual machines: Virtualization.framework reports it unsupported")
	}
	detail := "virtualization supported"
	if version, ok := probe["host_version"].(string); ok {
		detail = "macOS " + version + " on Apple Silicon; " + detail
	}
	add("virtualization", err, detail)
	config, configErr := m.Store.LoadConfig()
	if errors.Is(configErr, os.ErrNotExist) {
		config = nil
		configErr = nil
	}
	checking("disk", "checking free space and reusable images")
	free, freeErr := availableBytes(m.Store.Root)
	needed, requirementDetail, requirementErr := m.setupDiskRequirement(config)
	diskErr := errors.Join(freeErr, requirementErr)
	if diskErr == nil && free < needed {
		diskErr = fmt.Errorf("%.1f GiB free; the next macOS setup may need about %.1f GiB", float64(free)/(1<<30), float64(needed)/(1<<30))
	}
	diskDetail := fmt.Sprintf("%.1f GiB free", float64(free)/(1<<30))
	if requirementDetail != "" {
		diskDetail += "; " + requirementDetail
	}
	add("disk", diskErr, diskDetail)
	if configErr != nil {
		add("data", configErr, m.Store.Root)
		return report
	}
	if config == nil {
		add("data", nil, "no Mac machines yet; barn mac up creates the first")
		return report
	}
	add("data", nil, m.Store.Root)
	if config.DefaultBaseID != "" {
		base, err := m.Store.LoadBase(config.DefaultBaseID)
		if err == nil {
			err = m.validateBase(base)
		}
		add("base", err, config.DefaultBaseID)
	}
	checking("machines", "checking runtime and SSH for every machine")
	status, err := m.List(ctx, true)
	if err != nil {
		add("machines", err, "")
		return report
	}
	add("machines", nil, fmt.Sprintf("%d machines inspected", len(status.Machines)))
	routes, routeErr := m.routes(ctx)
	for _, view := range status.Machines {
		machine := view.machine
		base, err := m.Store.LoadBase(machine.BaseID)
		if err == nil {
			err = m.validateBase(base)
		}
		add(machine.Name+"_base", err, machine.BaseID)
		if machine.Initialized {
			add(machine.Name+"_ssh_keys", m.checkSSHMaterial(machine), "private key and pinned host key present")
		}
		for _, share := range machine.Shares {
			add(machine.Name+"_share_"+share.Name, checkShareSource(share), share.Path)
		}
		switch view.State {
		case "running":
			var sshErr error
			if machine.Initialized && view.SSH != "ready" {
				sshErr = fmt.Errorf("%s is running but SSH is %s", machine.Name, view.SSH)
				for _, warning := range view.Warnings {
					sshErr = fmt.Errorf("%w: %s", sshErr, warning)
				}
			}
			add(machine.Name, sshErr, "running, SSH "+view.SSH+", "+machine.Network.Address)
		case "stopped", "prepared":
			var networkErr error
			if routeErr != nil {
				networkErr = routeErr
			} else {
				networkErr = m.checkRoutesFree(machine, routes)
			}
			add(machine.Name, networkErr, view.State+", network "+machine.Network.Subnet+" is free")
		default:
			err := fmt.Errorf("%s is %s", machine.Name, view.State)
			if view.Error != "" {
				err = fmt.Errorf("%w: %s", err, view.Error)
			}
			add(machine.Name, failure.WithNext(err, "barn mac logs "+machine.Name), "")
		}
	}
	return report
}

// runnerLogPath names a machine's runtime log for diagnostics.
func (m *Manager) runnerLogPath(name string) (string, error) {
	dir, err := m.Store.MachinePath(name)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "runner.log"), nil
}
