package linuxvm

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pgsty/barn/internal/execx"
	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/image"
	"github.com/pgsty/barn/internal/platform"
	"github.com/pgsty/barn/internal/process"
	"github.com/pgsty/barn/internal/runtimepath"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
)

func TestSelectedRecreateAllowsPeerDriftAndStillPreflights(t *testing.T) {
	fixture, nodes := preparedStartFixture(t)
	t.Setenv("BARN_HOME", fixture.Deployment.Root)
	store := state.Store{Root: fixture.Deployment.Root}
	current, err := store.ReadDeployment()
	if err != nil {
		t.Fatal(err)
	}
	requested := cloneResolved(current.Resolved)
	for i := range requested.Nodes {
		requested.Nodes[i].Memory *= 2
	}
	manager := planFixtureManager(t)
	manager.Nodes = []string{"node-1"}
	preflightError := errors.New("fixture preflight failed")
	manager.hostPreflightFn = func(context.Context, platform.Profile, *spec.PrivateNetwork, execx.Runner) (networkBackend, error) {
		return networkBackend{}, preflightError
	}
	_, err = manager.RecreateResolved(context.Background(), requested)
	if !errors.Is(err, preflightError) {
		t.Fatalf("recreate: %v", err)
	}
	for _, node := range nodes {
		if _, err := os.Stat(node.RootDisk); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ReadNode(node.Node); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSelectedRecreateRejectsEnvelopeDriftBeforeDestroy(t *testing.T) {
	fixture, nodes := preparedStartFixture(t)
	t.Setenv("BARN_HOME", fixture.Deployment.Root)
	store := state.Store{Root: fixture.Deployment.Root}
	current, err := store.ReadDeployment()
	if err != nil {
		t.Fatal(err)
	}
	requested := cloneResolved(current.Resolved)
	requested.SSHUser = "operator"
	manager := planFixtureManager(t)
	manager.Nodes = []string{"meta"}
	if _, err := manager.RecreateResolved(context.Background(), requested); err == nil || !strings.Contains(err.Error(), "select all existing nodes") {
		t.Fatalf("selected envelope recreate was accepted: %v", err)
	}
	for _, node := range nodes {
		if _, err := os.Stat(node.RootDisk); err != nil {
			t.Fatalf("node %s was mutated before envelope validation: %v", node.Node, err)
		}
		if _, err := store.ReadNode(node.Node); err != nil {
			t.Fatalf("node %s state was mutated before envelope validation: %v", node.Node, err)
		}
	}
}

func TestDestroyAndStopReadStateOnlyAfterAcquiringLock(t *testing.T) {
	fixture, _ := preparedStartFixture(t)
	t.Setenv("BARN_HOME", fixture.Deployment.Root)
	held, err := acquireDeploymentLock(context.Background(), fixture.Deployment.Root, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Release() }()
	// A concurrent writer has not yet finished publishing state. Readers must
	// wait for its lock instead of acting on this intermediate snapshot.
	if err := os.WriteFile(filepath.Join(fixture.Deployment.Root, "state.json"), []byte("unfinished"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, operation := range []func(context.Context) (Status, error){(Manager{}).Destroy, (Manager{}).Stop} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		_, err := operation(ctx)
		cancel()
		if _, reason, _ := failure.Classify(err); reason != "deployment_busy" {
			t.Fatalf("read uncommitted state before lock: %v", err)
		}
	}
}

func TestDestroyPreservesUnrelatedListeningRuntime(t *testing.T) {
	fixture, nodes := preparedStartFixture(t)
	t.Setenv("BARN_HOME", fixture.Deployment.Root)
	writeDestroyKeyFixtures(t, fixture.Deployment.Root)
	node := nodes[0]
	if err := runtimepath.Ensure(node.Runtime.Directory, os.Getuid()); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", node.Runtime.QMP)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close(); _ = cleanupRuntime(node) }()
	if _, err := (Manager{}).Destroy(context.Background()); err == nil || !strings.Contains(err.Error(), "still in use") {
		t.Fatalf("destroy: %v", err)
	}
	if _, err := os.Lstat(node.Runtime.QMP); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(node.RootDisk); err != nil {
		t.Fatal(err)
	}
}

func TestReloadPreflightsBeforeStoppingExistingNodes(t *testing.T) {
	for _, failure := range []string{"host unavailable", "image unavailable"} {
		t.Run(failure, func(t *testing.T) {
			fixture, nodes := preparedStartFixture(t)
			t.Setenv("BARN_HOME", fixture.Deployment.Root)
			store := state.Store{Root: fixture.Deployment.Root}
			current, err := store.ReadDeployment()
			if err != nil {
				t.Fatal(err)
			}
			nodes[0].Phase = state.Running // no real process: any attempt to stop is a test failure
			if err := store.WriteNode(nodes[0]); err != nil {
				t.Fatal(err)
			}
			requested := cloneResolved(current.Resolved)
			requested.Nodes = append(requested.Nodes, spec.Node{Name: "node-2", Address: "10.10.10.12", CPUs: 1, Memory: 2 * spec.GiB, RootDisk: 8 * spec.GiB})
			manager := privateShareCapabilityManager(t, fixture, &rejectingPrivateShareRunner{})
			if failure == "host unavailable" {
				manager.hostPreflightFn = func(context.Context, platform.Profile, *spec.PrivateNetwork, execx.Runner) (networkBackend, error) {
					return networkBackend{}, errors.New(failure)
				}
			} else {
				manager.resolveImageFn = func(context.Context, string, string) (image.Entry, string, image.Metadata, error) {
					return image.Entry{}, "", image.Metadata{}, errors.New(failure)
				}
			}
			if _, err := manager.Reload(context.Background(), requested); err == nil || !strings.Contains(err.Error(), failure) {
				t.Fatalf("reload: %v", err)
			}
			after, err := store.ReadNode(nodes[0].Node)
			if err != nil || after.Phase != state.Running {
				t.Fatalf("node changed: %#v, %v", after, err)
			}
		})
	}
}

func TestPlanMixedRunningStoppedAndInvalidImage(t *testing.T) {
	fixture, nodes := preparedStartFixture(t)
	t.Setenv("BARN_HOME", fixture.Deployment.Root)
	store := state.Store{Root: fixture.Deployment.Root}
	current, err := store.ReadDeployment()
	if err != nil {
		t.Fatal(err)
	}
	startResizeProcess(t, &nodes[0], "-machine", "virt", "-accel", "hvf")
	if err := os.MkdirAll(nodes[0].Runtime.Directory, 0700); err != nil {
		t.Fatal(err)
	}
	serveResizeQMP(t, nodes[0], func(string) (any, bool) { return nil, true })
	nodes[1].Phase = state.Stopped
	for _, node := range nodes {
		if err := store.WriteNode(node); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := planFixtureManager(t).Plan(context.Background(), current.Resolved)
	if err != nil || plan.Action != "start" || strings.Join(plan.Start, ",") != "node-1" {
		t.Fatalf("plan: %#v, %v", plan, err)
	}
	current.Resolved.Nodes = append(current.Resolved.Nodes, spec.Node{Name: "node-2", Address: "10.10.10.12", CPUs: 1, Memory: 2 * spec.GiB, RootDisk: 8 * spec.GiB})
	plan, err = planFixtureManager(t).Plan(context.Background(), current.Resolved)
	if err != nil || plan.Action != "converge" || strings.Join(plan.Start, ",") != "node-1" || strings.Join(plan.Create, ",") != "node-2" {
		t.Fatalf("expansion with stopped peer: %#v, %v", plan, err)
	}
	selected := planFixtureManager(t)
	selected.Nodes = []string{"meta"}
	plan, err = selected.Plan(context.Background(), current.Resolved)
	if err != nil || plan.Action != "none" || len(plan.Create) != 0 {
		t.Fatalf("unselected new peer: %#v, %v", plan, err)
	}
	current.Resolved.Image = "nonexistent-test-image"
	if _, err := planFixtureManager(t).Plan(context.Background(), current.Resolved); err == nil {
		t.Fatal("unknown image accepted")
	}
}

// A whole-deployment recreate destroys every applied node, so an inventory that
// omits a stateful node must be refused before any stop, delete, or prompt.
func TestWholeRecreateRefusesNodeOmittedFromInventory(t *testing.T) {
	fixture, nodes := preparedStartFixture(t)
	t.Setenv("BARN_HOME", fixture.Deployment.Root)
	writeDestroyKeyFixtures(t, fixture.Deployment.Root)
	store := state.Store{Root: fixture.Deployment.Root}
	current, err := store.ReadDeployment()
	if err != nil {
		t.Fatal(err)
	}
	requested := cloneResolved(current.Resolved)
	requested.Nodes = requested.Nodes[:1]
	manager := planFixtureManager(t)
	preflights := 0
	manager.hostPreflightFn = func(context.Context, platform.Profile, *spec.PrivateNetwork, execx.Runner) (networkBackend, error) {
		preflights++
		return networkBackend{DarwinSocket: "/fixture/vmnet.sock"}, nil
	}
	if _, err := manager.RecreateTargets(requested); !errors.Is(err, ErrNodesRemoved) || !strings.Contains(err.Error(), "node-1") {
		t.Fatalf("recreate targets accepted an omitted node: %v", err)
	}
	_, err = manager.RecreateResolved(context.Background(), requested)
	if !errors.Is(err, ErrNodesRemoved) || !strings.Contains(err.Error(), "node-1") {
		t.Fatalf("whole recreate with an omitted node: %v", err)
	}
	if class, reason, next := failure.Classify(err); class != failure.Conflict || reason != "nodes_removed" || !strings.Contains(next, "barn destroy node-1") {
		t.Fatalf("classification = %s/%s/%q", class, reason, next)
	}
	if preflights != 0 {
		t.Fatalf("recreate reached host preflight %d time(s) before refusing", preflights)
	}
	for _, node := range nodes {
		if _, err := os.Stat(node.RootDisk); err != nil {
			t.Fatalf("node %s root disk was removed: %v", node.Node, err)
		}
		if _, err := store.ReadNode(node.Node); err != nil {
			t.Fatalf("node %s state was removed: %v", node.Node, err)
		}
	}
	if _, err := store.ReadDeployment(); err != nil {
		t.Fatalf("deployment state was removed: %v", err)
	}
}

// Whole-deployment recreate of a complete inventory names every applied node
// it replaces, which is what the confirmation prompt shows.
func TestRecreateTargetsNamesEveryAppliedNode(t *testing.T) {
	fixture, _ := preparedStartFixture(t)
	t.Setenv("BARN_HOME", fixture.Deployment.Root)
	current, err := (state.Store{Root: fixture.Deployment.Root}).ReadDeployment()
	if err != nil {
		t.Fatal(err)
	}
	manager := planFixtureManager(t)
	targets, err := manager.RecreateTargets(cloneResolved(current.Resolved))
	if err != nil || strings.Join(targets, ",") != "meta,node-1" {
		t.Fatalf("targets=%v err=%v", targets, err)
	}
	manager.Nodes = []string{"node-1"}
	targets, err = manager.RecreateTargets(cloneResolved(current.Resolved))
	if err != nil || strings.Join(targets, ",") != "node-1" {
		t.Fatalf("selected targets=%v err=%v", targets, err)
	}
}

func TestRecreateRechecksDeploymentAfterPreflight(t *testing.T) {
	fixture, nodes := preparedStartFixture(t)
	t.Setenv("BARN_HOME", fixture.Deployment.Root)
	store := state.Store{Root: fixture.Deployment.Root}
	current, err := store.ReadDeployment()
	if err != nil {
		t.Fatal(err)
	}
	manager := privateShareCapabilityManager(t, fixture, &rejectingPrivateShareRunner{})
	manager.hostPreflightFn = func(context.Context, platform.Profile, *spec.PrivateNetwork, execx.Runner) (networkBackend, error) {
		// Model another invocation publishing a newer inventory during preflight.
		next := current
		next.Resolved = cloneResolved(current.Resolved)
		next.Resolved.Nodes[0].CPUs++
		next.SpecHash, err = spec.Hash(next.Resolved)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.WriteDeployment(next); err != nil {
			t.Fatal(err)
		}
		return networkBackend{DarwinSocket: "/fixture/vmnet.sock"}, nil
	}
	_, err = manager.RecreateResolved(context.Background(), current.Resolved)
	if class, reason, _ := failure.Classify(err); class != failure.Conflict || reason != "deployment_changed" {
		t.Fatalf("recreate ignored concurrent change: %v", err)
	}
	for _, before := range nodes {
		after, err := store.ReadNode(before.Node)
		if err != nil {
			t.Fatal(err)
		}
		if after.Phase != before.Phase {
			t.Fatalf("stopped %s before rejecting new state", before.Node)
		}
		if _, err := os.Stat(before.RootDisk); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRecreateRechecksNewlyCommittedOmittedNode(t *testing.T) {
	fixture, nodes := preparedStartFixture(t)
	t.Setenv("BARN_HOME", fixture.Deployment.Root)
	store := state.Store{Root: fixture.Deployment.Root}
	current, err := store.ReadDeployment()
	if err != nil {
		t.Fatal(err)
	}
	pending, err := store.ReadNode("node-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(fixture.Deployment.Root, "nodes", "node-1", "state.json")); err != nil {
		t.Fatal(err)
	}
	requested := cloneResolved(current.Resolved)
	requested.Nodes = requested.Nodes[:1]
	manager := privateShareCapabilityManager(t, fixture, &rejectingPrivateShareRunner{})
	manager.hostPreflightFn = func(context.Context, platform.Profile, *spec.PrivateNetwork, execx.Runner) (networkBackend, error) {
		// Committing a pending node does not change the deployment's spec hash.
		if err := store.WriteNode(pending); err != nil {
			t.Fatal(err)
		}
		return networkBackend{DarwinSocket: "/fixture/vmnet.sock"}, nil
	}
	if _, err := manager.RecreateResolved(context.Background(), requested); !errors.Is(err, ErrNodesRemoved) {
		t.Fatalf("newly committed node was not protected: %v", err)
	}
	for _, node := range nodes {
		if _, err := store.ReadNode(node.Node); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(node.RootDisk); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPlanAuditsDeadRuntimeWithoutUpdatingState(t *testing.T) {
	f, d, nodes := retiredImageFixture(t, false)
	m := deploymentTestManager(t, f)
	n := nodes[0]
	n.Phase = state.Running
	n.ResizeIncomplete = true // Death clears a partial hotplug on the next start.
	n.Process = state.ProcessIdentity{PID: 999999999, Executable: n.Invocation.Binary, Started: "kinfo:1.000000", ArgvHash: process.ExpectedArgvHash(n.Invocation)}
	store := state.Store{Root: f.Deployment.Root}
	if err := store.WriteNode(n); err != nil {
		t.Fatal(err)
	}
	defer assertCatalogOperationsPreserveFiles(t, f, nodes)()
	plan, err := m.Plan(context.Background(), d)
	if err != nil || plan.Action != "start" || strings.Join(plan.Start, ",") != "meta" {
		t.Fatalf("plan: %+v, %v", plan, err)
	}
	if got := nodesWithoutCommittedStateForRoot(store.Root, d.Nodes[:1]); len(got) != 1 {
		t.Fatal("skipped address probe for dead runtime")
	}
}

func TestResizeWithRetiredImageAndPendingPeer(t *testing.T) {
	d, c, o := commitFixture(t, &fakePrivateDisks{failSubstring: "node-1/root.qcow2"})
	if _, err := commitPrepared(d, c, o, "test"); err != nil {
		t.Fatal(err)
	}
	if err := finalizePrepared(d, "meta"); err != nil {
		t.Fatal(err)
	}
	m := deploymentTestManager(t, startOptions{Deployment: d})
	m.lookupImageFn = func(context.Context, string, string) (image.Entry, error) {
		return image.Entry{}, errors.New("retired release")
	}
	desired := cloneResolved(c.Resolved)
	desired.Nodes[0].CPUs++
	p, err := m.Plan(context.Background(), desired)
	if err != nil || p.Action != "resize" || strings.Join(p.Resize, ",") != "meta" || len(p.Create) != 0 || len(p.Images) != 1 || !strings.Contains(p.Images[0], "@test") {
		t.Fatalf("plan: %+v, %v", p, err)
	}
	if _, err := m.Resize(context.Background(), desired); err != nil {
		t.Fatal(err)
	}
	store := state.Store{Root: d.Root}
	updated, err := store.ReadDeployment()
	if err != nil || updated.Resolved.Nodes[0].CPUs != desired.Nodes[0].CPUs {
		t.Fatalf("resize: %+v %v", updated, err)
	}
	if _, err := store.ReadNode("node-1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending peer: %v", err)
	}
	m.Nodes = nil
	if _, err := m.Resize(context.Background(), desired); err == nil || !strings.Contains(err.Error(), "node-1") {
		t.Fatalf("whole resize ignored pending peer: %v", err)
	}
}

func TestExpansionKeepsEffectiveDiskFilesystemAndHash(t *testing.T) {
	f, d, nodes := retiredImageFixture(t, false)
	m := deploymentTestManager(t, f)
	m.Nodes = nil
	desired := cloneResolved(d)
	desired.Nodes[0].Disks[0].Filesystem = ""
	desired.Nodes = append(desired.Nodes, spec.Node{Name: "node-2", Address: "10.10.10.12", CPUs: 1, Memory: spec.GiB, RootDisk: 8 * spec.GiB})
	ctx := context.Background()
	p, err := m.Plan(ctx, desired)
	if err != nil || p.Action != "converge" || strings.Join(p.Create, ",") != "node-2" {
		t.Fatalf("plan: %+v, %v", p, err)
	}
	profile, err := m.nativeProfile()
	if err != nil {
		t.Fatal(err)
	}
	up, err := m.inspectExistingForUp(ctx, desired, p.Nodes, profile, networkBackend{})
	if err != nil {
		t.Fatal(err)
	}
	hash, err := spec.Hash(up.requested)
	if err != nil || hash != p.SpecHash {
		t.Fatalf("plan and up hashes differ: %s %s %v", p.SpecHash, hash, err)
	}
	store := state.Store{Root: f.Deployment.Root}
	if err := ensureDeploymentState(store, desiredDeploymentState(up.requested, hash, "test", time.Now())); err != nil {
		t.Fatal(err)
	}
	nHash, err := spec.NodeHash(up.requested, "meta")
	if err != nil || nHash != nodes[0].SpecHash {
		t.Fatalf("committed node hash changed: %s, %v", nHash, err)
	}
}

func TestPlanIncludesInterruptedOnlineResize(t *testing.T) {
	f, d, nodes := retiredImageFixture(t, false)
	m := deploymentTestManager(t, f)
	store := state.Store{Root: f.Deployment.Root}
	n := nodes[0]
	startResizeProcess(t, &n, "-machine", "virt", "-accel", "hvf")
	n.Runtime.QMP = filepath.Join(shortRuntimeBase(t, "barn-plan-"), "q.sock")
	serveResizeQMP(t, n, func(string) (any, bool) { return nil, true })
	n.ResizeIncomplete = true
	if err := store.WriteNode(n); err != nil {
		t.Fatal(err)
	}
	defer assertCatalogOperationsPreserveFiles(t, f, nodes)()
	p, err := m.Plan(context.Background(), d)
	if err != nil || p.Action != "resize" || strings.Join(p.Resize, ",") != n.Node || !strings.Contains(strings.Join(p.Changes, " "), "incomplete") {
		t.Fatalf("pending resize omitted: %+v %v", p, err)
	}
	m.Nodes = []string{nodes[1].Node}
	if p, err := m.Plan(context.Background(), d); err != nil || len(p.Resize) != 0 {
		t.Fatalf("included unselected node: %+v %v", p, err)
	}
}
