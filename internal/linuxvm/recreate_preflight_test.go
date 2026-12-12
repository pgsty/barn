package linuxvm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/pgsty/barn/internal/execx"
	"github.com/pgsty/barn/internal/image"
	netpreflight "github.com/pgsty/barn/internal/network/preflight"
	"github.com/pgsty/barn/internal/platform"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
)

func deploymentTestManager(t *testing.T, fixture startOptions) Manager {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BARN_HOME", fixture.Deployment.Root)
	m := privateShareCapabilityManager(t, fixture, &rejectingPrivateShareRunner{})
	m.BarnVersion = "test"
	m.Nodes = []string{"meta"}
	m.lookupImageFn = func(_ context.Context, alias, arch string) (image.Entry, error) {
		return image.Entry{Alias: alias, Arch: arch, Release: "new", SHA256: strings.Repeat("b", 64), Boot: "uefi", VirtualSize: 4 * spec.GiB}, nil
	}
	return m
}

func TestRecreateRejectsInvalidResourcesBeforeRemoval(t *testing.T) {
	for _, field := range []string{"memory", "root", "data"} {
		t.Run(field, func(t *testing.T) {
			f, d, nodes := retiredImageFixture(t, false)
			defer assertCatalogOperationsPreserveFiles(t, f, nodes)()
			m := deploymentTestManager(t, f)
			d.Nodes[0].Image = "d13"
			want := "512 bytes"
			switch field {
			case "memory":
				d.Nodes[0].Memory = 4_000_000_000
				want = "MiB-aligned"
			case "root":
				d.Nodes[0].RootDisk = 65_001_000_000
			case "data":
				d.Nodes[0].Disks[0].Size = 65_001_000_000
			}
			if _, err := m.Plan(context.Background(), d); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("plan: %v", err)
			}
			if _, err := m.RecreateResolved(context.Background(), d); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("recreate: %v", err)
			}
		})
	}
}

func TestRecreateChecksChangedAddressBeforeRemoval(t *testing.T) {
	for _, probe := range []string{"network", "ssh"} {
		t.Run(probe, func(t *testing.T) {
			f, d, nodes := retiredImageFixture(t, false)
			m := deploymentTestManager(t, f)
			startResizeProcess(t, &nodes[0], "-machine", "virt", "-accel", "hvf")
			store := state.Store{Root: f.Deployment.Root}
			if err := store.WriteNode(nodes[0]); err != nil {
				t.Fatal(err)
			}
			stale := nodes[0]
			stale.SpecHash = strings.Repeat("0", 64)
			if err := store.WriteNode(stale); err != nil {
				t.Fatal(err)
			}
			if got := nodesWithoutCommittedStateForRoot(store.Root, d.Nodes[:1]); len(got) != 1 {
				t.Fatal("exempted a different committed node definition")
			}
			if err := store.WriteNode(nodes[0]); err != nil {
				t.Fatal(err)
			}
			if got := nodesWithoutCommittedStateForRoot(store.Root, d.Nodes[:1]); len(got) != 0 {
				t.Fatalf("probed own live address: %+v", got)
			}
			defer assertCatalogOperationsPreserveFiles(t, f, nodes)()
			const target = "10.10.10.70"
			d.Nodes[0].Address = target
			m.networkPreflightFn = func(_ context.Context, _ platform.Profile, q netpreflight.Request, _ execx.Runner) netpreflight.Report {
				if strings.Join(q.Addresses, ",") != target {
					t.Fatalf("addresses = %v", q.Addresses)
				}
				if probe == "network" {
					return netpreflight.Report{Findings: []netpreflight.Finding{{Severity: netpreflight.Error, Evidence: target + " already accepts SSH"}}}
				}
				return netpreflight.Report{Ready: true}
			}
			m.dialSSHAddressFn = func(_, address string) (net.Conn, error) {
				if address != target+":22" {
					t.Fatalf("dial %q", address)
				}
				a, b := net.Pipe()
				_ = b.Close()
				return a, nil
			}
			if _, err := m.RecreateResolved(context.Background(), d); err == nil || !strings.Contains(err.Error(), "already accepts SSH") {
				t.Fatalf("recreate: %v", err)
			}
		})
	}
}

type missingDeviceRunner struct{ probed, missing string }

func (r *missingDeviceRunner) Run(_ context.Context, bin string, args ...string) (execx.Result, error) {
	if len(args) == 2 && args[0] == "-device" && args[1] == "help" {
		r.probed = bin
		return execx.Result{Stdout: []byte(strings.Replace(bootDevicesHelp, r.missing, r.missing+"-extra", 1) + " virtio-9p-pci")}, nil
	}
	return execx.Result{}, fmt.Errorf("unexpected command %s %v", bin, args)
}

func TestDeviceProbePrecedesReplacementAndRestart(t *testing.T) {
	for _, missing := range []string{"virtserialport", "scsi-cd", "virtio-blk-pci", "virtio-net-pci"} {
		for _, action := range []string{"recreate", "restart", "start"} {
			t.Run(action+"/"+missing, func(t *testing.T) {
				f, d, nodes := retiredImageFixture(t, false)
				defer assertCatalogOperationsPreserveFiles(t, f, nodes)()
				m := deploymentTestManager(t, f)
				runner := &missingDeviceRunner{missing: missing}
				m.execRunner = runner
				want := nodes[0].Invocation.Binary
				var err error
				switch action {
				case "recreate":
					d.Nodes[0].Image = "d13"
					want = "/fixture/qemu-system-aarch64"
					_, err = m.RecreateResolved(t.Context(), d)
				case "restart":
					_, err = m.Restart(t.Context())
				case "start":
					_, err = m.Start(t.Context())
				}
				var capability *CapabilityError
				if !errors.As(err, &capability) || !strings.Contains(err.Error(), missing) || runner.probed != want {
					t.Fatalf("%s: probed %s, want %s: %v", action, runner.probed, want, err)
				}
			})
		}
	}
}
