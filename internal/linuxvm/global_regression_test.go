package linuxvm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/fsutil"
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

func TestGlobalNukeMovedHome(t *testing.T) {
	for _, name := range []string{"applied", "residual", "retained"} {
		t.Run(name, func(t *testing.T) {
			opts := isolatedDiscovery(t)
			fixture, _ := preparedStartFixture(t)
			root := fixture.Deployment.Root
			markFixtureDiskPersistent(t, state.Store{Root: root})
			writeDestroyKeyFixtures(t, root)
			opts.Registry = &state.HomeRegistry{Dir: t.TempDir()}
			if err := opts.Registry.Register(t.Context(), root, "up", ""); err != nil {
				t.Fatal(err)
			}
			wantNodes := 2
			switch name {
			case "residual":
				if err := os.Remove(filepath.Join(root, "state.json")); err != nil {
					t.Fatal(err)
				}
			case "retained":
				if _, err := (Manager{DataRoot: root}).Destroy(t.Context()); err != nil {
					t.Fatal(err)
				}
				wantNodes = 0
			}
			target := moveHomeBehindSymlink(t, root)
			if name != "retained" {
				opts.CurrentHome, opts.DefaultHome = root, target
			}
			// A retained disk can be found only through the registered path.
			discover := func(forNuke bool) GlobalStatus {
				t.Helper()
				opts.ForNuke = forNuke
				status, err := DiscoverGlobal(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				if len(status.Homes) != 1 || status.Homes[0].Root != target || status.Summary.TotalNodes != wantNodes || status.Homes[0].PersistentDisks != 1 {
					t.Fatalf("unexpected discovery (ForNuke=%t): %+v", forNuke, status)
				}
				return status
			}
			discover(false)
			preview := discover(true)
			result, err := NukeGlobal(t.Context(), preview, GlobalNukeOptions{GlobalDiscoverOptions: opts})
			if err != nil || len(result.Homes) != 1 || result.Homes[0].DestroyedNodes != wantNodes || result.Homes[0].DeletedPersistentDisks != 1 {
				t.Fatalf("nuke result=%+v error=%v", result, err)
			}
			if info, err := os.Lstat(root); err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("home link changed: %v", err)
			}
			if _, err := os.Stat(filepath.Join(root, "base.qcow2")); err != nil {
				t.Fatalf("unrelated file changed: %v", err)
			}
			for _, name := range []string{"nodes", "disks", "state.json", "keys/id_ed25519"} {
				if _, err := os.Lstat(filepath.Join(target, name)); !os.IsNotExist(err) {
					t.Errorf("%s remains: %v", name, err)
				}
			}
		})
	}
}

func TestGlobalNukeRejectsRetargetedHomeAndLinkedArtifacts(t *testing.T) {
	opts := isolatedDiscovery(t)
	fixture, _ := preparedStartFixture(t)
	root := fixture.Deployment.Root
	opts.CurrentHome = root
	target := moveHomeBehindSymlink(t, root)
	preview, err := DiscoverGlobal(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if err := os.Symlink(other, root); err != nil {
		t.Fatal(err)
	}
	result, err := NukeGlobal(t.Context(), preview, GlobalNukeOptions{GlobalDiscoverOptions: opts})
	if class, _, _ := failure.Classify(err); class != failure.Conflict || result.State != "failed" || result.Message == "" {
		t.Fatalf("changed home result=%+v error=%v", result, err)
	}
	if _, err := os.Stat(filepath.Join(target, "nodes", "meta", "root.qcow2")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(other, "keys")); err != nil {
		t.Fatal(err)
	}
	if _, err := DiscoverGlobal(t.Context(), opts); err == nil || !strings.Contains(err.Error(), filepath.Join(fsutil.CanonicalOrClean(other), "keys")) {
		t.Fatalf("linked keys directory was not rejected: %v", err)
	}
}

func TestGlobalNukeOrphanWithSymlinkedHome(t *testing.T) {
	opts := isolatedDiscovery(t)
	root := filepath.Join(opts.UserHome, ".barn")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	proc := fixtureBarnQEMUProcess(t, root, "meta", "7c9e6679-7425-40de-944b-e07fc1f90ae7", 59123, 54001)
	opts.Processes = []process.LiveProcess{proc}
	target := moveHomeBehindSymlink(t, root)
	status, err := DiscoverGlobal(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Homes) != 1 || status.Homes[0].Root != target || status.Summary.OrphanedNodes != 1 {
		t.Fatalf("unexpected orphan discovery: %+v", status)
	}
	var stopped []process.Identity
	_, err = NukeGlobal(t.Context(), status, GlobalNukeOptions{
		GlobalDiscoverOptions: opts,
		StopOrphan: func(_ context.Context, orphan OrphanedQEMU) error {
			stopped = append(stopped, orphan.Identity)
			return nil
		},
	})
	if err != nil || len(stopped) != 1 || stopped[0] != proc.Identity {
		t.Fatalf("stopped=%v error=%v", stopped, err)
	}
}

func TestGlobalDiscoveryKeepsOrphanWithBrokenHomeLink(t *testing.T) {
	opts := isolatedDiscovery(t)
	opts.ForNuke = false
	fixture, _ := preparedStartFixture(t)
	opts.CurrentHome = fixture.Deployment.Root
	root := filepath.Join(opts.UserHome, "old")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	proc := fixtureBarnQEMUProcess(t, root, "worker", "7c9e6679-7425-40de-944b-e07fc1f90ae7", 59123, 54001)
	opts.Processes = []process.LiveProcess{proc}
	if err := os.Rename(root, root+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", root); err != nil {
		t.Fatal(err)
	}
	status, err := DiscoverGlobal(t.Context(), opts)
	if err != nil || len(status.Homes) != 2 || !status.Homes[0].Current || status.Summary.OrphanedNodes != 1 || status.Homes[1].State != "orphaned" {
		t.Fatalf("lost current home or orphan: %+v, %v", status, err)
	}
	opts.ForNuke = true
	if _, err := DiscoverGlobal(t.Context(), opts); err == nil {
		t.Fatal("accepted a broken link for removal")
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

func TestGlobalIgnoresUnrelatedOldLocations(t *testing.T) {
	opts := isolatedDiscovery(t)
	fixture, _ := preparedStartFixture(t)
	t.Setenv("BARN_HOME", fixture.Deployment.Root)
	opts.Registry = &state.HomeRegistry{Dir: t.TempDir()}
	old := t.TempDir()
	if err := opts.Registry.Register(t.Context(), old, "up", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(old, filepath.Join(t.TempDir(), "retired")); err != nil {
		t.Fatal(err)
	}
	unrelated := t.TempDir()
	if err := os.Mkdir(filepath.Join(unrelated, "projects"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(unrelated, old); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		for _, nuke := range []bool{false, true} {
			opts.ForNuke = nuke
			view, err := DiscoverGlobal(t.Context(), opts)
			if err != nil || len(view.Homes) != 1 || view.Homes[0].Root != fsutil.CanonicalOrClean(fixture.Deployment.Root) {
				t.Fatalf("ForNuke=%t, homes=%v, err=%v", opts.ForNuke, view.Homes, err)
			}
		}
	}
	check()
	if err := os.Symlink("missing", filepath.Join(opts.UserHome, ".barn")); err != nil {
		t.Fatal(err)
	}
	check()
	t.Setenv("BARN_HOME", "")
	if _, err := DiscoverGlobal(t.Context(), opts); err == nil {
		t.Fatal("ignored a broken link selected as the current home")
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
