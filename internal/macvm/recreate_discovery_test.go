package macvm

import (
	"context"
	"os"
	"testing"
)

func TestListAndNetworkReserveInterruptedRecreate(t *testing.T) {
	m, _ := testManager(t)
	old := testMachine(t, m, "dev", "10.10.30.0/24", true)
	held := holdStore(t, m.Store)
	if err := m.Store.BeginRecreate(held, old); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		status, err := m.List(context.Background(), false)
		if err != nil || len(status.Machines) != 1 || status.Machines[0].Name != old.Name {
			t.Fatalf("lost pending recreate: %+v, %v", status.Machines, err)
		}
		if _, err := m.allocateNetwork(context.Background(), old.Network.Subnet, "another"); err == nil {
			t.Fatal("reassigned pending subnet")
		}
	}
	check()
	path, err := m.Store.MachinePath(old.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	check()
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	check()
	if got, err := m.Store.loadMachine(old.Name); err != nil || got.InstanceID != old.InstanceID {
		t.Fatalf("failed to recover: %+v, %v", got, err)
	}
}

func TestListDoesNotRestoreAnActiveRecreate(t *testing.T) {
	m, _ := testManager(t)
	old := testMachine(t, m, "dev", "10.10.30.0/24", true)
	held := holdStore(t, m.Store)
	defer func() { _ = held.Release() }()
	if err := m.Store.BeginRecreate(held, old); err != nil {
		t.Fatal(err)
	}
	next := *old
	id, err := NewInstanceID()
	if err != nil {
		t.Fatal(err)
	}
	next.InstanceID = id
	if err := m.Store.SaveMachine(held, &next); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"cloning", "committed"} {
		if phase == "committed" {
			if err := m.Store.FinalizeRecreate(held, old.Name); err != nil {
				t.Fatal(err)
			}
		}
		machines, err := m.Store.ListMachines()
		if err != nil || len(machines) != 1 || machines[0].InstanceID != id {
			t.Fatalf("%s: %+v, %v", phase, machines, err)
		}
	}
}
