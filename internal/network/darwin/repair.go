package darwin

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/pgsty/barn/internal/network/subnet"
)

// Repair reuses the verified installed binaries and interface identity. It
// never downloads or replaces the host-global installation to restart it.
func (e Executor) Repair(ctx context.Context, mode, cidr string, restart bool) error {
	if err := e.validate(); err != nil {
		return noHostChanges(err)
	}
	plan, installed, err := e.readInstalled(ctx)
	if err != nil {
		return noHostChanges(err)
	}
	if !installed || plan.State.Mode != mode || plan.State.CIDR != cidr {
		return noHostChanges(errors.New("network repair requires the matching installed mode and subnet"))
	}
	layout, err := subnet.Parse(cidr)
	if err != nil {
		return noHostChanges(err)
	}
	before, err := e.snapshotExactHostInterfaces(ctx, layout)
	if err != nil {
		return noHostChanges(err)
	}
	needsRestart := restart
	if !needsRestart {
		// Permission repair alone must not disconnect running VMs. Only reuse
		// a socket with the expected ownership that actually accepts clients.
		if _, observed := before[plan.Interface.BSDName]; !observed || e.rootStat(ctx, SocketPath, "root", "staff", "770", "Socket") != nil {
			needsRestart = true
		} else if connection, dialErr := net.DialTimeout("unix", SocketPath, time.Second); dialErr != nil {
			needsRestart = true
		} else {
			_ = connection.Close()
		}
	}
	if needsRestart {
		if err := e.verifySharingSubnet(ctx, layout); err != nil {
			return err
		}
	}
	if _, err := e.repairLogDirectory(ctx); err != nil {
		return err
	}
	if !needsRestart {
		return nil
	}
	delete(before, plan.Interface.BSDName)
	if err := e.restartService(ctx); err != nil {
		return err
	}
	if err := e.waitSocket(ctx); err != nil {
		return err
	}
	bsdName, err := e.waitNewExactHostInterface(ctx, layout, before)
	if err != nil {
		return err
	}
	plan, err = plan.WithBSDInterface(bsdName)
	if err != nil {
		return err
	}
	staging, err := os.MkdirTemp(e.StagingParent, "barn-network-repair-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	if err := e.publishInterfaceIdentity(ctx, staging, plan); err != nil {
		return fmt.Errorf("network repair could not verify %s ownership: %w", cidr, err)
	}
	return nil
}

// Called only after readInstalled has verified the root-owned installation.
func (e Executor) restartService(ctx context.Context) error {
	service := "system/" + ServiceID
	if _, err := e.Root.Run(ctx, "/bin/launchctl", "print", service); err != nil {
		if _, err := e.Root.Run(ctx, "/bin/launchctl", "bootstrap", "system", PlistPath); err != nil {
			return err
		}
	}
	if _, err := e.Root.Run(ctx, "/bin/launchctl", "enable", service); err != nil {
		return err
	}
	_, err := e.Root.Run(ctx, "/bin/launchctl", "kickstart", "-k", service)
	return err
}
