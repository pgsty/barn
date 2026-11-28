package setup

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"github.com/pgsty/barn/internal/execx"
	netpreflight "github.com/pgsty/barn/internal/network/preflight"
	"github.com/pgsty/barn/internal/network/subnet"
)

var candidateNetworks = []string{
	"172.31.251.0/24",
	"172.31.252.0/24",
	"192.168.250.0/24",
	"192.168.251.0/24",
}

func selectionAddresses(selection Selection, filter func([]string) []string) []string {
	addresses := make([]string, 0, len(selection.Resolved.Nodes))
	for _, node := range selection.Resolved.Nodes {
		if node.Address != "" {
			addresses = append(addresses, node.Address)
		}
	}
	if filter != nil {
		return filter(addresses)
	}
	return addresses
}

// InspectNetwork evaluates host network readiness for selection's subnet and
// node addresses.
func InspectNetwork(ctx context.Context, selection Selection, runner execx.Runner, filterAddresses func([]string) []string) (netpreflight.Report, error) {
	if selection.Resolved.Private == nil {
		return netpreflight.Report{}, errors.New("the inventory has no Barn network")
	}
	layout, err := subnet.Parse(selection.Resolved.Private.CIDR)
	if err != nil {
		return netpreflight.Report{}, err
	}
	return netpreflight.Run(ctx, netpreflight.Request{
		OS: runtime.GOOS, Arch: runtime.GOARCH, Purpose: netpreflight.Install,
		Layout: layout, Addresses: selectionAddresses(selection, filterAddresses),
	}, netpreflight.Probe{Runner: runner}), nil
}

func reusableInstalledNetwork(report netpreflight.Report) string {
	if netpreflight.ReadableInstallation(report.Installation.Status) && report.Installation.CIDR != "" && report.Installation.Healthy {
		return report.Installation.CIDR
	}
	return ""
}

// SelectNetwork inspects selection's network and, when selection is an
// untouched generated template without an explicit --cidr, automatically reuses
// a healthy installed Barn subnet or picks the first conflict-free fallback /24.
func SelectNetwork(ctx context.Context, selection *Selection, runner execx.Runner, filterAddresses func([]string) []string) (netpreflight.Report, error) {
	report, err := InspectNetwork(ctx, *selection, runner, filterAddresses)
	if err != nil {
		return report, err
	}
	if report.Ready {
		return report, nil
	}
	if !selection.Generated || selection.ExplicitNetwork {
		return report, nil
	}
	if installed := reusableInstalledNetwork(report); installed != "" {
		if err := selection.Rebase(installed); err != nil {
			return report, err
		}
		return InspectNetwork(ctx, *selection, runner, filterAddresses)
	}
	if report.Installation.Status != "" && report.Installation.Status != "absent" {
		return report, nil
	}
	for _, candidate := range candidateNetworks {
		if candidate == report.CIDR {
			continue
		}
		original := *selection
		if err := selection.Rebase(candidate); err != nil {
			*selection = original
			continue
		}
		candidateReport, candidateErr := InspectNetwork(ctx, *selection, runner, filterAddresses)
		if candidateErr == nil && candidateReport.Ready {
			return candidateReport, nil
		}
		*selection = original
	}
	return report, nil
}

// ConstrainNetworkMode resolves the effective host network mode and records a
// state conflict when an explicit --mode disagrees with the installed macOS mode.
func ConstrainNetworkMode(report netpreflight.Report, requested string, explicit bool) (netpreflight.Report, string) {
	if report.OS != "darwin" {
		return report, "bridge"
	}
	effective := requested
	if !netpreflight.ReadableInstallation(report.Installation.Status) || report.Installation.Mode == "" {
		return report, effective
	}
	if !explicit {
		return report, report.Installation.Mode
	}
	if report.Installation.Mode == requested {
		return report, requested
	}
	report.Findings = append(report.Findings, netpreflight.Finding{
		Code:     "installation.mode_mismatch",
		Severity: netpreflight.Error,
		Class:    netpreflight.State,
		Evidence: fmt.Sprintf("installed=%s requested=%s", report.Installation.Mode, requested),
		Fix:      fmt.Sprintf("rerun setup without --mode to reuse %s, or stop the deployment, uninstall the owned network, then rerun with --mode %s", report.Installation.Mode, requested),
	})
	report.Ready = false
	if report.ExitCode < 4 {
		report.ExitCode = 4
	}
	return report, effective
}

// NeedsNetworkInstall reports whether setup must install or repair the host network.
func NeedsNetworkInstall(report netpreflight.Report) bool {
	return report.Installation.Status == "" || report.Installation.Status == "absent" || report.CanRepair()
}

// NetworkRepairNeedsRestart reports whether a repairable installation requires
// restarting its host service rather than only recreating its log directory.
func NetworkRepairNeedsRestart(report netpreflight.Report) bool {
	for _, finding := range report.Findings {
		if finding.Severity == netpreflight.Error && finding.Code != "installation.log_directory" {
			return true
		}
	}
	return false
}

// NetworkAction describes what setup will do with the network: install, repair,
// reuse installed, or blocked.
func NetworkAction(report *netpreflight.Report) string {
	switch {
	case report == nil:
		return "install"
	case report.CanRepair():
		return "repair"
	case !report.Ready:
		return "blocked"
	case NeedsNetworkInstall(*report):
		return "install"
	default:
		return "reuse installed"
	}
}

// FindingError joins every error-level preflight finding into one actionable error.
func FindingError(report netpreflight.Report) error {
	lines := make([]string, 0, len(report.Findings)+1)
	for _, finding := range report.Findings {
		if finding.Severity != netpreflight.Error {
			continue
		}
		line := finding.Evidence
		if finding.Fix != "" {
			line += "; fix: " + finding.Fix
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		lines = append(lines, "the Barn network is not ready")
	}
	return errors.New(strings.Join(lines, "\n"))
}
