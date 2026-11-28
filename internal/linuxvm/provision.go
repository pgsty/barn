package linuxvm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/provision"
	"github.com/pgsty/barn/internal/sshkeys"
	"github.com/pgsty/barn/internal/state"
)

// ProvisionOptions configures one explicit guest provisioning run.
type ProvisionOptions struct {
	Sudo        bool
	Parallelism int
	Timeout     time.Duration
	// OnStart, when non-nil, is invoked once targets and audit pre-checks pass,
	// immediately before remote script execution begins.
	OnStart func(targets []string)
}

// Provision runs script across the selected running nodes while holding the
// exclusive deployment lock and recording start/completion audit events.
func (m Manager) Provision(parent context.Context, script provision.Script, options ProvisionOptions) (provision.Report, error) {
	if m.OperationID == "" {
		return provision.Report{}, errors.New("provision requires an operation ID")
	}
	if options.Parallelism < 1 {
		return provision.Report{}, failure.New(failure.Usage, errors.New("provision parallelism must be positive"))
	}
	if options.Timeout <= 0 {
		return provision.Report{}, failure.New(failure.Usage, errors.New("provision timeout must be greater than zero"))
	}
	deployment, err := m.openDeployment(false)
	if err != nil {
		return provision.Report{}, err
	}
	ctx, cancel := context.WithTimeout(parent, options.Timeout)
	defer cancel()
	deploymentLock, err := acquireDeploymentLock(ctx, deployment.Root, false, nil)
	if err != nil {
		return provision.Report{}, failure.New(failure.Conflict, err)
	}
	locked := true
	defer func() {
		if locked {
			_ = deploymentLock.Release()
		}
	}()
	deploymentState, err := (state.Store{Root: deployment.Root}).ReadDeployment()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return provision.Report{}, failure.New(failure.Conflict, fmt.Errorf("provision requires an existing running deployment: %w", err))
		}
		return provision.Report{}, failure.New(failure.Integrity, fmt.Errorf("read deployment state for provision: %w", err))
	}
	addresses := resolvedNodeAddresses(deploymentState.Resolved)
	connections, connectionErr := m.connectionsLocked(ctx, deployment, deploymentLock)
	if connectionErr != nil {
		var artifactError *sshkeys.SSHArtifactError
		if errors.As(connectionErr, &artifactError) {
			return provision.Report{}, failure.New(failure.Integrity, connectionErr)
		}
		return provision.Report{}, connectionErr
	}
	targets := make([]provision.Target, 0, len(connections))
	selectedNames := make([]string, 0, len(connections))
	for _, connection := range connections {
		if connection.Host != "127.0.0.1" {
			return provision.Report{}, failure.New(failure.Integrity, fmt.Errorf("will not provision node %s: its SSH endpoint is not on loopback", connection.Node))
		}
		targets = append(targets, provision.Target{
			Node: connection.Node, Address: addresses[connection.Node], User: connection.User, Port: connection.Port,
			PrivateKey: connection.PrivateKey, KnownHosts: connection.KnownHosts, HostKeyAlias: connection.HostKeyAlias,
		})
		selectedNames = append(selectedNames, connection.Node)
	}
	sshPath, err := m.lookPath("ssh")
	if err != nil {
		return provision.Report{}, failure.New(failure.Capability, err)
	}
	sshPath, err = filepath.Abs(sshPath)
	if err != nil {
		return provision.Report{}, failure.New(failure.Capability, err)
	}
	startMessage := fmt.Sprintf("script_sha256=%s bytes=%d sudo=%t parallel=%d targets=%s", script.SHA256, script.Size, options.Sudo, options.Parallelism, strings.Join(selectedNames, ","))
	if err := m.RecordEvent(ctx, "provision", "info", "starting "+startMessage); err != nil {
		return provision.Report{}, fmt.Errorf("will not provision without recording it in the event log: %w", err)
	}
	if options.OnStart != nil {
		options.OnStart(selectedNames)
	}
	report, err := (provision.Executor{
		Runner:      provision.SSHRunner{SSHPath: sshPath, Progress: m.Progress},
		Parallelism: options.Parallelism,
		OperationID: m.OperationID,
		Progress:    m.Progress,
	}).Execute(ctx, script, targets, options.Sudo)
	if errors.Is(parent.Err(), context.Canceled) {
		return provision.Report{}, context.Canceled
	}
	if err != nil {
		return provision.Report{}, err
	}
	resultParts := make([]string, 0, len(report.Results))
	for _, result := range report.Results {
		resultParts = append(resultParts, fmt.Sprintf("%s=exit:%d,duration:%dms", result.Node, result.ExitCode, result.DurationMS))
	}
	level := "info"
	if report.Failed != 0 {
		level = "error"
	}
	auditContext, auditCancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
	auditErr := m.RecordEvent(auditContext, "provision", level, fmt.Sprintf("completed script_sha256=%s successful=%d failed=%d results=%s", script.SHA256, report.Successful, report.Failed, strings.Join(resultParts, ";")))
	auditCancel()
	if auditErr != nil {
		report.AuditError = "remote execution completed but its audit event could not be appended: " + auditErr.Error()
	}
	releaseErr := deploymentLock.Release()
	locked = false
	if releaseErr != nil {
		if report.AuditError != "" {
			report.AuditError += "; "
		}
		report.AuditError += "release deployment lock: " + releaseErr.Error()
	}
	return report, nil
}
