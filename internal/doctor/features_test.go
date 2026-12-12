package doctor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pgsty/barn/internal/execx"
	"github.com/pgsty/barn/internal/timejob"
)

func TestDoctorDistinguishesRequiredAndOptionalDevices(t *testing.T) {
	const core = "virtio-blk-pci virtio-net-pci virtio-scsi-pci scsi-cd "
	bad := deviceChecks(strings.Replace(core, "virtio-blk-pci", "virtio-blk-pci-transitional", 1)+"virtio-serial-pci virtserialport", nil)
	if bad[0].Status != Error || !strings.Contains(bad[0].Evidence, "virtio-blk-pci") {
		t.Fatalf("missing exact block device: %+v", bad)
	}
	for _, test := range []struct {
		help         string
		clock, share Status
	}{
		{core + "virtio-serial-pci virtserialport virtio-9p-pci", OK, OK},
		{core + "virtio-serial-pci virtserialport", OK, Warn},
		{core + "virtio-serial-pci-transitional virtserialport", Error, Warn},
		{core + "virtio-serial-pci virtio-9p-pci", Error, OK},
	} {
		r := Report{Checks: deviceChecks(test.help, nil)}
		if r.HasErrors() != (test.clock == Error) || r.Checks[1].Status != test.clock || r.Checks[2].Status != test.share {
			t.Fatalf("%s: %+v", test.help, r)
		}
	}
	r := Report{Checks: []Check{backupCheck(errors.New("schema lacks required backup option"))}}
	if r.HasErrors() || r.Checks[0].Status != Warn || !strings.Contains(r.Checks[0].Fix, "offline") || backupCheck(nil).Status != OK {
		t.Fatal(r)
	}
}

type unavailableTimer struct{}

func (unavailableTimer) Run(context.Context, string, ...string) (execx.Result, error) {
	return execx.Result{ExitCode: 1}, errors.New("scheduler unavailable")
}
func TestDoctorSchedulerIsReadOnlyAndRespectsPolicy(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "empty")
	t.Setenv("HOME", home)
	t.Setenv("BARN_HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	p := Probe{Runner: unavailableTimer{}}
	if c := p.schedulerCheck(t.Context()); c.Status != Warn || !strings.Contains(c.Evidence, "unavailable") {
		t.Fatalf("%+v", c)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatalf("doctor wrote to HOME: %v %v", entries, err)
	}
	if _, err := timejob.SetPolicy(t.Context(), root, nil, false); err != nil {
		t.Fatal(err)
	}
	if c := p.schedulerCheck(t.Context()); c.Status != OK || !strings.Contains(c.Evidence, "disabled") {
		t.Fatalf("%+v", c)
	}
}
