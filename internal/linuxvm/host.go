package linuxvm

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/pgsty/barn/internal/execx"
	darwinnet "github.com/pgsty/barn/internal/network/darwin"
	netpreflight "github.com/pgsty/barn/internal/network/preflight"
	"github.com/pgsty/barn/internal/network/subnet"
	"github.com/pgsty/barn/internal/platform"
	"github.com/pgsty/barn/internal/spec"
)

type CapabilityError struct {
	Reason string
	Cause  error
}

func (e *CapabilityError) Error() string { return e.Reason }
func (e *CapabilityError) Unwrap() error { return e.Cause }

func expectedPrivateLayout(expected *spec.PrivateNetwork) (subnet.Layout, error) {
	if expected == nil {
		return subnet.Layout{}, errors.New("host preflight requires an expected network")
	}
	layout, err := subnet.Parse(expected.CIDR)
	if err != nil {
		return subnet.Layout{}, err
	}
	if expected.HostAddress != layout.HostAddress() || expected.DHCPEnd != layout.DHCPEnd() {
		return subnet.Layout{}, errors.New("expected private network does not match its /24 layout")
	}
	return layout, nil
}

func qemuVersionPreflight(ctx context.Context, profile platform.Profile, runner execx.Runner) (string, platform.Version, error) {
	if profile.QEMUBinary == "" {
		return "", platform.Version{}, errors.New("host profile has no QEMU binary")
	}
	qemuPath, err := platform.FindQEMUBinary(profile, exec.LookPath)
	if err != nil {
		return "", platform.Version{}, err
	}
	result, err := runner.Run(ctx, qemuPath, "--version")
	if err != nil {
		return "", platform.Version{}, fmt.Errorf("probe QEMU version: %w", err)
	}
	version, err := platform.ValidateQEMUVersion(profile, string(result.Stdout)+string(result.Stderr))
	if err != nil {
		return "", platform.Version{}, err
	}
	return qemuPath, version, nil
}

func selectDarwinBackend(version platform.Version, netdevHelp, socket string) Backend {
	streamReconnectMS := version.AtLeast(platform.Version{Major: 10, Minor: 2}) && strings.Contains(netdevHelp, "stream")
	if !streamReconnectMS {
		return Backend{DarwinSocket: socket, DarwinUseFD: true}
	}
	return Backend{DarwinSocket: socket, ReconnectMS: 1000}
}

func resolveBackend(ctx context.Context, profile platform.Profile, layout subnet.Layout, report netpreflight.Report, qemuPath string, qemuVersion platform.Version, runner execx.Runner) (Backend, error) {
	if !report.Ready {
		reason := report.Installation.Problem
		if reason == "" && len(report.Findings) > 0 {
			reason = report.Findings[0].Evidence
		}
		if reason == "" {
			reason = "Barn host network is not ready"
		}
		return Backend{}, &CapabilityError{Reason: reason}
	}
	switch profile.OS {
	case "darwin":
		netdevResult, netdevErr := runner.Run(ctx, qemuPath, "-machine", "none", "-netdev", "help")
		if netdevErr != nil {
			return Backend{}, &CapabilityError{Reason: netdevErr.Error(), Cause: netdevErr}
		}
		backend := selectDarwinBackend(qemuVersion, string(netdevResult.Stdout)+string(netdevResult.Stderr), darwinnet.SocketPath)
		backend.NetworkCIDR, backend.HostAddress, backend.DHCPEnd = layout.CIDR(), layout.HostAddress(), layout.DHCPEnd()
		return backend, nil
	case "linux":
		if report.Installation.HelperPath == "" {
			return Backend{}, &CapabilityError{Reason: "installed Linux network lacks qemu-bridge-helper"}
		}
		return Backend{
			LinuxBridgeHelper: report.Installation.HelperPath,
			NetworkCIDR:       layout.CIDR(),
			HostAddress:       layout.HostAddress(),
			DHCPEnd:           layout.DHCPEnd(),
		}, nil
	default:
		return Backend{}, &CapabilityError{Reason: fmt.Sprintf("host preflight does not support %s", profile.OS)}
	}
}

func resolveBackendFromPreflight(ctx context.Context, profile platform.Profile, layout subnet.Layout, report netpreflight.Report, runner execx.Runner) (Backend, error) {
	if runner == nil {
		return Backend{}, &CapabilityError{Reason: "host preflight requires a command runner"}
	}
	if profile.OS != "darwin" && profile.OS != "linux" {
		return Backend{}, &CapabilityError{Reason: fmt.Sprintf("host preflight does not support %s", profile.OS)}
	}
	qemuPath, qemuVersion, err := qemuVersionPreflight(ctx, profile, runner)
	if err != nil {
		return Backend{}, &CapabilityError{Reason: err.Error(), Cause: err}
	}
	return resolveBackend(ctx, profile, layout, report, qemuPath, qemuVersion, runner)
}

func PreflightHost(ctx context.Context, profile platform.Profile, expected *spec.PrivateNetwork, runner execx.Runner) (Backend, error) {
	if runner == nil {
		return Backend{}, &CapabilityError{Reason: "host preflight requires a command runner"}
	}
	if profile.OS != "darwin" && profile.OS != "linux" {
		return Backend{}, &CapabilityError{Reason: fmt.Sprintf("host preflight does not support %s", profile.OS)}
	}
	layout, err := expectedPrivateLayout(expected)
	if err != nil {
		return Backend{}, &CapabilityError{Reason: err.Error()}
	}
	qemuPath, qemuVersion, err := qemuVersionPreflight(ctx, profile, runner)
	if err != nil {
		return Backend{}, &CapabilityError{Reason: err.Error(), Cause: err}
	}
	request := netpreflight.Request{OS: profile.OS, Arch: profile.Arch, Purpose: netpreflight.Use, Layout: layout}
	report := netpreflight.Run(ctx, request, netpreflight.Probe{Runner: runner})
	return resolveBackend(ctx, profile, layout, report, qemuPath, qemuVersion, runner)
}
