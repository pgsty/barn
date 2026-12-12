package linuxvm

import (
	"context"
	"errors"
	"net"
	"os/exec"
	"time"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/execx"
	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/image"
	"github.com/pgsty/barn/internal/lock"
	netpreflight "github.com/pgsty/barn/internal/network/preflight"
	"github.com/pgsty/barn/internal/network/subnet"
	"github.com/pgsty/barn/internal/platform"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/sshkeys"
	"github.com/pgsty/barn/internal/state"
)

type imageResolver func(context.Context, string, string) (image.Entry, string, image.Metadata, error)
type imageLookup func(context.Context, string, string) (image.Entry, error)
type hostPreflightFunc func(context.Context, platform.Profile, *spec.PrivateNetwork, execx.Runner) (networkBackend, error)
type networkPreflightFunc func(context.Context, platform.Profile, netpreflight.Request, execx.Runner) netpreflight.Report

type NetworkPreflightError struct{ Report netpreflight.Report }

func (e *NetworkPreflightError) FailureClass() failure.Class {
	if class := e.Report.FailureClass(); class != "" {
		return class
	}
	return failure.Runtime
}
func (e *NetworkPreflightError) FailureReason() string { return "network_preflight" }

func (e *NetworkPreflightError) Error() string {
	for _, finding := range e.Report.Findings {
		if finding.Severity == netpreflight.Error {
			message := finding.Evidence
			if finding.Fix != "" {
				message += "; fix: " + finding.Fix
			}
			return message
		}
	}
	return "private network preflight failed"
}

type Manager struct {
	DataRoot            string
	retryGuestSetup     bool
	BarnVersion         string
	OperationID         string
	execRunner          execx.Runner
	sshReadyTimeout     time.Duration
	Parallelism         *int
	Repository          string
	Progress            activity.Reporter
	NoWait              bool
	RollbackFailed      bool
	resolveImageFn      imageResolver
	lookupImageFn       imageLookup
	imageSession        *image.CatalogSession
	hostPreflightFn     hostPreflightFunc
	networkPreflightFn  networkPreflightFunc
	nativeProfileFn     func() (platform.Profile, error)
	lookPathFn          func(string) (string, error)
	firmwareLookupFn    func(platform.Profile, string) (platform.Firmware, error)
	dialSSHAddressFn    func(string, string) (net.Conn, error)
	Nodes               []string
	ImmediateStop       bool
	allowPartialDestroy bool
	confirmedScope      *nukeScope
	dropFromSpec        bool
}

func (m Manager) report(phase, message string) {
	m.Progress.Report(activity.Event{Phase: phase, Message: message})
}

func (m Manager) runner() execx.Runner {
	if m.execRunner != nil {
		return m.execRunner
	}
	return execx.OSRunner{Timeout: 15 * time.Second, OutputLimit: 1 << 20}
}

func (m Manager) nativeProfile() (platform.Profile, error) {
	if m.nativeProfileFn != nil {
		return m.nativeProfileFn()
	}
	return platform.Native()
}

func (m Manager) lookPath(name string) (string, error) {
	if m.lookPathFn != nil {
		return m.lookPathFn(name)
	}
	return exec.LookPath(name)
}

func (m Manager) firmwareForBoot(profile platform.Profile, boot string) (platform.Firmware, error) {
	if m.firmwareLookupFn != nil {
		return m.firmwareLookupFn(profile, boot)
	}
	return platform.FindFirmwareForBoot(profile, boot)
}

func (m Manager) readyTimeout(resolved spec.Resolved) (time.Duration, error) {
	if m.sshReadyTimeout < 0 {
		return 0, errors.New("manager readiness timeout must be positive")
	}
	if m.sshReadyTimeout > 0 {
		return m.sshReadyTimeout, nil
	}
	return resolved.SSHWaitTimeout()
}

func (m Manager) openDeployment(create bool) (deploymentInfo, error) {
	return openDeploymentForRoot(m.DataRoot, create)
}

func (m Manager) preflight(ctx context.Context, profile platform.Profile, resolved spec.Resolved) (networkBackend, error) {
	if resolved.Private == nil {
		return networkBackend{}, &CapabilityError{Reason: "host preflight requires a resolved network"}
	}
	layout, layoutErr := subnet.Parse(resolved.Private.CIDR)
	if layoutErr != nil {
		return networkBackend{}, &CapabilityError{Reason: layoutErr.Error()}
	}
	currentRoot := ""
	if deploymentValue, rootErr := m.openDeployment(false); rootErr == nil {
		currentRoot = deploymentValue.Root
	}
	uncommitted := nodesWithoutCommittedStateForRoot(currentRoot, resolved.Nodes)
	addresses := make([]string, 0, len(uncommitted))
	for _, node := range uncommitted {
		addresses = append(addresses, node.Address)
	}
	request := netpreflight.Request{OS: profile.OS, Arch: profile.Arch, Purpose: netpreflight.Use, Layout: layout, Addresses: addresses}
	var report netpreflight.Report
	if m.networkPreflightFn != nil {
		report = m.networkPreflightFn(ctx, profile, request, m.runner())
	} else {
		report = netpreflight.Run(ctx, request, netpreflight.Probe{Runner: m.runner()})
		AnnotateForeignAddressConflicts(ctx, currentRoot, addresses, &report)
	}
	if !report.Ready {
		return networkBackend{}, &NetworkPreflightError{Report: report}
	}
	if m.hostPreflightFn != nil {
		return m.hostPreflightFn(ctx, profile, resolved.Private, m.runner())
	}
	return resolveBackendFromPreflight(ctx, profile, layout, report, m.runner())
}

func (m Manager) imageDataRoot() (string, error) {
	deploymentValue, err := m.openDeployment(false)
	if err != nil {
		return "", err
	}
	return deploymentValue.Root, nil
}

// ensureImageSession opens the local image catalog once per command so every
// node resolves against the same revision. Tests may inject ResolveImage and
// LookupImage instead; the catalog is never read from the network here.
func (m *Manager) ensureImageSession() error {
	if m.imageSession != nil || (m.resolveImageFn != nil && m.lookupImageFn != nil) {
		return nil
	}
	dataRoot, err := m.imageDataRoot()
	if err != nil {
		return err
	}
	service := image.Service{
		DataRoot:          dataRoot,
		Repository:        m.Repository,
		Runner:            m.execRunner,
		Progress:          m.Progress,
		ReferenceLockPath: state.AllocatorLockPath(dataRoot),
		CheckCacheInUse:   CheckImageCacheInUse(dataRoot),
	}
	session, err := service.OpenCatalog()
	if err != nil {
		return err
	}
	m.imageSession = session
	return nil
}

func (m *Manager) resolveOneImage(ctx context.Context, alias, arch string) (image.Entry, string, image.Metadata, error) {
	if m.resolveImageFn != nil {
		return m.resolveImageFn(ctx, alias, arch)
	}
	if err := m.ensureImageSession(); err != nil {
		return image.Entry{}, "", image.Metadata{}, err
	}
	return m.imageSession.ResolveArch(ctx, alias, arch)
}

func (m *Manager) lookupOneImage(ctx context.Context, alias, arch string) (image.Entry, error) {
	if m.lookupImageFn != nil {
		return m.lookupImageFn(ctx, alias, arch)
	}
	if err := m.ensureImageSession(); err != nil {
		return image.Entry{}, err
	}
	return m.imageSession.LookupArch(ctx, alias, arch)
}

func (m Manager) ensureKeys(ctx context.Context, deploymentValue deploymentInfo) (_ string, _ string, _ string, returnErr error) {
	deploymentLock, err := acquireDeploymentLock(ctx, deploymentValue.Root, false, m.Progress)
	if err != nil {
		return "", "", "", err
	}
	defer func() {
		returnErr = lock.JoinRelease(returnErr, deploymentLock, "deployment key initialization lock")
	}()
	store := state.Store{Root: deploymentValue.Root}
	if deploymentState, err := store.ReadDeployment(); err == nil {
		for _, definition := range deploymentState.Resolved.Nodes {
			if _, err := store.ReadNode(definition.Name); err == nil {
				return sshkeys.EnsureExistingKeys(ctx, m.runner(), deploymentValue.Root)
			} else if !missingPath(err) {
				return "", "", "", err
			}
		}
	} else if !missingPath(err) {
		return "", "", "", err
	}
	return sshkeys.EnsureKeys(ctx, m.runner(), deploymentValue.Root)
}
