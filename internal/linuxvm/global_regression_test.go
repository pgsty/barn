package linuxvm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pgsty/barn/internal/process"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/timejob"
)

func isolatedDiscovery(t *testing.T) GlobalDiscoverOptions {
	t.Helper()
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	t.Setenv("BARN_HOME", filepath.Join(userHome, ".barn"))
	t.Setenv("XDG_RUNTIME_DIR", "")
	return GlobalDiscoverOptions{ForNuke: true, UserHome: userHome, Registry: &state.HomeRegistry{}, ProcessesSet: true, InspectTime: func(context.Context) (timejob.Status, error) { return timejob.Status{}, nil }}
}

// Moving an existing deployment leaves the original absolute paths in node
// records and in any QEMU processes that were already running.
func moveHomeBehindSymlink(t *testing.T, root string) string {
	t.Helper()
	target := filepath.Join(t.TempDir(), "moved lab")
	if err := os.Rename(root, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, root); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func TestRecordEventUsesCurrentNodeDirectoryAfterMovingHome(t *testing.T) {
	m, store, _ := snapshotFixture(t)
	m.DataRoot = moveHomeBehindSymlink(t, store.Root)
	m.OperationID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	if err := os.Remove(store.Root); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), store.Root); err != nil {
		t.Fatal(err)
	}
	if err := m.RecordEvent(t.Context(), "up", "info", "moved home"); err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(filepath.Join(m.DataRoot, "nodes", "meta", "qemu.log"))
	if err != nil || !strings.Contains(string(log), "moved home") {
		t.Fatalf("current log: %s, %v", log, err)
	}
}

func TestGlobalDiscoveryRetainsSameNameOrphan(t *testing.T) {
	opts := isolatedDiscovery(t)
	fixture, nodes := preparedStartFixture(t)
	root := fixture.Deployment.Root
	opts.CurrentHome = root
	opts.DefaultHome = root
	node := nodes[0]
	if err := os.Remove(filepath.Join(root, "nodes", node.Node, "state.json")); err != nil {
		t.Fatal(err)
	}
	opts.Processes = []process.LiveProcess{fixtureBarnQEMUProcess(t, root, node.Node, node.VMUUID, 59123, 54001)}
	status, err := DiscoverGlobal(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if status.Summary.OrphanedNodes != 1 || status.Summary.RunningNodes != 1 {
		t.Fatalf("orphaned=%d running=%d nodes=%+v", status.Summary.OrphanedNodes, status.Summary.RunningNodes, status.Homes[0].Nodes)
	}
}

func TestGlobalDiscoveryLeavesInterruptedStateAlone(t *testing.T) {
	opts := isolatedDiscovery(t)
	fixture, nodes := preparedStartFixture(t)
	root := fixture.Deployment.Root
	opts.CurrentHome, opts.DefaultHome = root, root
	node := nodes[0]
	node.Phase = state.Starting
	store := state.Store{Root: root}
	if err := store.WriteNode(node); err != nil {
		t.Fatal(err)
	}
	if _, err := DiscoverGlobal(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	got, err := store.ReadNode(node.Node)
	if err != nil {
		t.Fatal(err)
	}
	if got.Phase != state.Starting {
		t.Fatalf("discovery rewrote phase %s to %s", node.Phase, got.Phase)
	}
}

func TestGlobalNukeWithMissingDeploymentState(t *testing.T) {
	opts := isolatedDiscovery(t)
	fixture, _ := preparedStartFixture(t)
	root := fixture.Deployment.Root
	opts.CurrentHome, opts.DefaultHome = root, root
	markFixtureDiskPersistent(t, state.Store{Root: root})
	if err := os.Remove(filepath.Join(root, "state.json")); err != nil {
		t.Fatal(err)
	}
	status, err := DiscoverGlobal(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Homes) != 1 || status.Homes[0].PersistentDisks != 1 {
		t.Fatalf("missing attached persistent disk in preview: %+v", status.Homes)
	}
	outcome, stage, err := nukeHome(context.Background(), status.Homes[0], GlobalNukeOptions{GlobalDiscoverOptions: opts})
	if err != nil || outcome.DestroyedNodes != 2 || outcome.DeletedPersistentDisks != 1 {
		t.Fatalf("stage=%s outcome=%+v error=%v", stage, outcome, err)
	}
	if _, err := os.Stat(filepath.Join(root, "nodes")); !os.IsNotExist(err) {
		t.Fatalf("residual nodes remain: %v", err)
	}
}

func TestGlobalDiscoveryRejectsIncompleteDiskInventory(t *testing.T) {
	opts := isolatedDiscovery(t)
	fixture, _ := preparedStartFixture(t)
	root := fixture.Deployment.Root
	opts.CurrentHome, opts.DefaultHome = root, root
	dir := filepath.Join(root, "disks", "meta", "data")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(dir, ".pending.json")
	if err := os.WriteFile(pending, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, forNuke := range []bool{false, true} {
		opts.ForNuke = forNuke
		if _, err := DiscoverGlobal(context.Background(), opts); err == nil {
			t.Fatalf("discovery accepted incomplete inventory (ForNuke=%t)", forNuke)
		}
		if data, err := os.ReadFile(pending); err != nil || string(data) != "{}" {
			t.Fatalf("discovery changed pending marker: %q, %v", data, err)
		}
	}
}

func TestGlobalReusedLedgerPathIsExcluded(t *testing.T) {
	opts := isolatedDiscovery(t)
	registry := state.HomeRegistry{Dir: t.TempDir()}
	opts.Registry = &registry
	root := filepath.Join(t.TempDir(), "lab")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(context.Background(), root, "up", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root, root+"-retired"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "keys"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "keys", "id_ed25519"), []byte("unrelated fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	status, err := DiscoverGlobal(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, home := range status.Homes {
		if home.Root == root {
			t.Fatalf("reused directory appeared in nuke scope as state=%s has_keys=%t", home.State, home.HasKeys)
		}
	}
}

func TestGlobalOrphanDiscoveryAcrossRuntimeEnvironments(t *testing.T) {
	opts := isolatedDiscovery(t)
	xdg, err := os.MkdirTemp("/tmp", "br-xdg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(xdg) })
	xdg, err = filepath.EvalSymlinks(xdg)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", xdg)
	root := filepath.Join(t.TempDir(), "deleted")
	opts.Processes = []process.LiveProcess{fixtureBarnQEMUProcess(t, root, "meta", "7c9e6679-7425-40de-944b-e07fc1f90ae7", 59123, 54001)}
	t.Setenv("XDG_RUNTIME_DIR", "")
	status, err := DiscoverGlobal(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if status.Summary.RunningNodes != 1 {
		t.Fatalf("running=%d orphaned=%d", status.Summary.RunningNodes, status.Summary.OrphanedNodes)
	}
}

func TestGlobalConfirmedScopeRejectsReplacement(t *testing.T) {
	opts := isolatedDiscovery(t)
	fixture, _ := preparedStartFixture(t)
	root := fixture.Deployment.Root
	opts.CurrentHome, opts.DefaultHome = root, root
	writeDestroyKeyFixtures(t, root)
	if err := os.Rename(root, root+".new"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	writeDestroyKeyFixtures(t, root)
	reg := state.HomeRegistry{Dir: t.TempDir()}
	opts.Registry = &reg
	if err := reg.Register(context.Background(), root, "up", ""); err != nil {
		t.Fatal(err)
	}
	preview, err := DiscoverGlobal(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Homes) != 1 || preview.Summary.TotalNodes != 0 {
		t.Fatalf("unexpected preview: %+v", preview)
	}
	if err := os.Rename(root, root+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root+".new", root); err != nil {
		t.Fatal(err)
	}
	outcome, _, err := nukeHome(context.Background(), preview.Homes[0], GlobalNukeOptions{GlobalDiscoverOptions: opts})
	if _, e := os.Stat(filepath.Join(root, "nodes", "meta", "root.qcow2")); e != nil {
		t.Fatalf("replacement node changed: %v", e)
	}
	if err == nil {
		t.Fatalf("confirmed %d nodes, destroyed %d, action=%s", preview.Summary.TotalNodes, outcome.DestroyedNodes, outcome.Action)
	}
}

func TestGlobalReportsUnavailableHomeLedger(t *testing.T) {
	opts := isolatedDiscovery(t)
	registry := state.HomeRegistry{Dir: t.TempDir()}
	opts.Registry = &registry
	if err := os.WriteFile(filepath.Join(registry.Dir, "homes.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := DiscoverGlobal(context.Background(), opts)
	if err == nil {
		t.Fatalf("unreadable registry produced a successful empty inventory")
	}
}

func TestGlobalNukeRejectsDiskReplacementWithinSameHome(t *testing.T) {
	opts := isolatedDiscovery(t)
	fixture, _ := preparedStartFixture(t)
	root := fixture.Deployment.Root
	opts.CurrentHome, opts.DefaultHome = root, root
	preview, err := DiscoverGlobal(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(root, "nodes", "meta", "root.qcow2")
	if err := os.Rename(disk, filepath.Join(root, "original-disk")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(disk, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	_, stage, err := nukeHome(context.Background(), preview.Homes[0], GlobalNukeOptions{GlobalDiscoverOptions: opts})
	if stage != "scope" || err == nil {
		t.Fatalf("replacement was not rejected at scope check: %s, %v", stage, err)
	}
	if data, err := os.ReadFile(disk); err != nil || string(data) != "replacement" {
		t.Fatalf("replacement was touched: %v", err)
	}
}
