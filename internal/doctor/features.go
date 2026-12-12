package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/pgsty/barn/internal/qemu"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/timejob"
)

func deviceChecks(help string, err error) []Check {
	if err != nil {
		return []Check{{Name: "devices", Status: Error, Evidence: err.Error(), Fix: "inspect the selected QEMU binary with -device help"}}
	}
	required := Check{Name: "devices", Status: OK, Evidence: "virtio-blk-pci, virtio-net-pci, virtio-scsi-pci and scsi-cd available"}
	if e := qemu.ValidateBootDeviceHelp(help); e != nil {
		required.Status, required.Evidence, required.Fix = Error, e.Error(), "install QEMU with VirtIO block, network and SCSI CD support"
	}
	clock := Check{Name: "time-channel", Status: OK, Evidence: "virtio-serial-pci and virtserialport available"}
	if e := qemu.ValidateTimeDeviceHelp(help); e != nil {
		clock.Status, clock.Evidence, clock.Fix = Error, e.Error(), "install QEMU with VirtIO serial support before starting or recreating guests"
	}
	share := Check{Name: "host-shares", Status: OK, Evidence: "virtio-9p-pci available"}
	if e := qemu.ValidateShareDeviceHelp(help); e != nil {
		share.Status, share.Evidence, share.Fix = Warn, e.Error(), "install a QEMU build with VirtFS to use host shares"
	}
	return []Check{required, clock, share}
}

func backupCheck(err error) Check {
	if err != nil {
		return Check{Name: "online-snapshot", Status: Warn, Evidence: err.Error(), Fix: "stop selected guests to save offline or upgrade QEMU to enable live backups"}
	}
	return Check{Name: "online-snapshot", Status: OK, Evidence: "QMP supports blockdev-backup with on-cbw-error=break-snapshot"}
}

func (p Probe) schedulerCheck(ctx context.Context) Check {
	fail := func(err error) Check {
		return Check{Name: "time-scheduler", Status: Warn, Evidence: err.Error(), Fix: "inspect barn time auto status and retry barn time auto enable in a user session"}
	}
	policy, err := timejob.ReadPolicy()
	if err != nil {
		return fail(err)
	}
	if !policy.Enabled {
		return Check{Name: "time-scheduler", Status: OK, Evidence: "automatic time sync is disabled by policy"}
	}
	root, err := state.ResolveDataRoot()
	if err != nil {
		return fail(err)
	}
	job, err := timejob.Current(root)
	if err != nil {
		return fail(err)
	}
	job.Runner = p.runner()
	status, err := job.Status(ctx)
	if err != nil {
		return fail(err)
	}
	if status.SchedulerError != "" {
		return fail(errors.New(status.SchedulerError))
	}
	if !status.Installed || !status.Active {
		if _, err := os.Lstat(filepath.Join(root, "state.json")); errors.Is(err, os.ErrNotExist) && !status.Installed && !status.Active {
			return Check{Name: "time-scheduler", Status: OK, Evidence: status.Scheduler + " will be installed by barn up"}
		}
		return fail(fmt.Errorf("%s is not installed and active", status.Scheduler))
	}
	return Check{Name: "time-scheduler", Status: OK, Evidence: fmt.Sprintf("%s active, checking every %ds and after resume", status.Scheduler, status.CheckSeconds)}
}
