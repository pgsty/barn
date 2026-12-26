package linuxvm

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pgsty/barn/internal/image"
	"github.com/pgsty/barn/internal/platform"
	"github.com/pgsty/barn/internal/process"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/vm"
)

type fakeNodeLifecycle struct {
	mu           sync.Mutex
	active       int
	maxActive    int
	failStart    map[string]bool
	failReady    map[string]bool
	warnings     []state.GuestWarning
	waitCalls    int
	abortCalls   []string
	abortError   error
	beforeReturn func(state.NodeState)
}

func (fake *fakeNodeLifecycle) Start(_ context.Context, node state.NodeState) (process.Identity, error) {
	fake.mu.Lock()
	fake.active++
	if fake.active > fake.maxActive {
		fake.maxActive = fake.active
	}
	fake.mu.Unlock()
	defer func() {
		fake.mu.Lock()
		fake.active--
		fake.mu.Unlock()
	}()
	time.Sleep(10 * time.Millisecond)
	if fake.failStart[node.Node] {
		return process.Identity{}, errors.New("injected QEMU start failure")
	}
	if fake.beforeReturn != nil {
		fake.beforeReturn(node)
	}
	pid := 100
	if node.Node != "meta" {
		pid++
	}
	return process.Identity{PID: pid, Executable: node.Invocation.Binary, Started: "test-start", ArgvHash: "test-argv-hash"}, nil
}

func (fake *fakeNodeLifecycle) AbortStart(_ context.Context, node state.NodeState, _ process.Identity) error {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.abortCalls = append(fake.abortCalls, node.Node)
	return fake.abortError
}

func (fake *fakeNodeLifecycle) WaitReady(_ context.Context, node state.NodeState, _ time.Duration) ([]state.GuestWarning, error) {
	fake.mu.Lock()
	fake.waitCalls++
	fake.mu.Unlock()
	if fake.failReady[node.Node] {
		return nil, errors.New("injected readiness failure")
	}
	return fake.warnings, nil
}

func TestStartPreparedNoWaitStopsAtVerifiedProcessStart(t *testing.T) {
	config, _ := preparedStartFixture(t)
	config.NoWait = true
	fake := &fakeNodeLifecycle{failStart: map[string]bool{}, failReady: map[string]bool{"meta": true, "node-1": true}}
	config.Lifecycle = fake
	outcomes, err := startPrepared(context.Background(), config)
	if err != nil || len(readyNames(outcomes)) != 0 || len(runningNames(outcomes)) != 2 || !outcomes[0].ReadinessSkipped || len(startFailures(outcomes)) != 0 {
		t.Fatalf("no-wait outcomes=%#v err=%v", outcomes, err)
	}
	fake.mu.Lock()
	waitCalls := fake.waitCalls
	fake.mu.Unlock()
	if waitCalls != 0 {
		t.Fatalf("no-wait invoked guest readiness %d time(s)", waitCalls)
	}
}

// The boot preflight reads the qcow2 backing name without opening the base.
func writeBootOverlay(t *testing.T, path, base string) {
	t.Helper()
	header := make([]byte, 104)
	copy(header, "QFI\xfb")
	binary.BigEndian.PutUint32(header[4:], 3)
	binary.BigEndian.PutUint64(header[8:], uint64(len(header)))
	binary.BigEndian.PutUint32(header[16:], uint32(len(base)))
	binary.BigEndian.PutUint32(header[20:], 16)
	binary.BigEndian.PutUint64(header[24:], 8<<30)
	if err := os.WriteFile(path, append(header, base...), 0600); err != nil {
		t.Fatal(err)
	}
}

func writeStandaloneDisk(t *testing.T, path string, size int64) {
	t.Helper()
	header := make([]byte, 104)
	copy(header, "QFI\xfb")
	binary.BigEndian.PutUint32(header[4:], 3)
	binary.BigEndian.PutUint32(header[20:], 16)
	binary.BigEndian.PutUint64(header[24:], uint64(size))
	binary.BigEndian.PutUint32(header[100:], uint32(len(header)))
	if err := os.WriteFile(path, header, 0600); err != nil {
		t.Fatal(err)
	}
}

func preparedStartFixture(t *testing.T) (startOptions, []state.NodeState) {
	t.Helper()
	deploymentValue, prepareConfig, outcomes := commitFixture(t, &fakePrivateDisks{})
	committed, err := commitPrepared(deploymentValue, prepareConfig, outcomes, "test-version")
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(deploymentValue.Root, "images", image.CacheFile("u24", "test", "arm64", ""))
	if err := os.MkdirAll(filepath.Dir(base), 0700); err != nil {
		t.Fatal(err)
	}
	writeStandaloneDisk(t, base, committed.Nodes[0].Image.VirtualSize)
	if err := os.Chmod(base, 0400); err != nil {
		t.Fatal(err)
	}
	for _, node := range committed.Nodes {
		writeBootOverlay(t, node.RootDisk, base)
		for _, disk := range node.DataDisks {
			writeStandaloneDisk(t, disk.Path, disk.Size)
		}
		if err := finalizePrepared(deploymentValue, node.Node); err != nil {
			t.Fatal(err)
		}
	}
	return startOptions{
		Deployment: deploymentValue, Nodes: []string{"meta", "node-1"},
		Concurrency: 2, ReadyTimeout: time.Second, SetupRuntime: func(string) error { return nil },
	}, committed.Nodes
}

func TestStartRejectsReplacedHomeOrDisk(t *testing.T) {
	for _, replace := range []string{"home", "disk", "marker"} {
		t.Run(replace, func(t *testing.T) {
			config, nodes := preparedStartFixture(t)
			root := config.Deployment.Root
			if _, err := platform.HomeID(root, true); err != nil {
				t.Fatal(err)
			}
			l := nativeLifecycle{Deployment: config.Deployment}
			prepared, err := l.PrepareStart(nodes[0])
			if err != nil {
				t.Fatal(err)
			}
			switch replace {
			case "home":
				other, _ := preparedStartFixture(t)
				if err := os.Rename(root, root+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(other.Deployment.Root, root); err != nil {
					t.Fatal(err)
				}
			case "disk":
				path := prepared.DataDisks[0].Path
				if err := os.Rename(path, path+".old"); err != nil {
					t.Fatal(err)
				}
				writeStandaloneDisk(t, path, prepared.DataDisks[0].Size)
			case "marker":
				if err := os.Remove(filepath.Join(root, ".barn-home-id")); err != nil {
					t.Fatal(err)
				}
				if _, err := platform.HomeID(root, true); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := l.Start(t.Context(), prepared); err == nil || !strings.Contains(err.Error(), "changed") {
				t.Fatalf("missed replacement of %s: %v", replace, err)
			}
		})
	}
}

func TestStartChecksActualOverlayBacking(t *testing.T) {
	config, nodes := preparedStartFixture(t)
	root := config.Deployment.Root
	l := nativeLifecycle{Deployment: config.Deployment}
	base := filepath.Join(root, "images", image.CacheFile("u24", "test", "arm64", ""))
	if err := os.Rename(base, base+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(base+".old", base); err != nil {
		t.Fatal(err)
	}
	if _, err := l.PrepareStart(nodes[0]); err == nil {
		t.Fatal("accepted a linked base")
	}
	if err := os.Rename(base+".old", base); err != nil {
		t.Fatal(err)
	}
	writeBootOverlay(t, nodes[0].RootDisk, filepath.Join(root, "base.qcow2"))
	if _, err := l.PrepareStart(nodes[0]); err == nil {
		t.Fatal("accepted a foreign backing path in the root disk")
	}
	writeBootOverlay(t, nodes[0].RootDisk, strings.Repeat("a", 1024))
	if _, err := l.PrepareStart(nodes[0]); err == nil || !strings.Contains(err.Error(), "invalid qcow2 backing name") {
		t.Fatalf("unbounded qcow2 backing name: %v", err)
	}
	if err := os.Truncate(nodes[0].RootDisk, 20); err != nil {
		t.Fatal(err)
	}
	if _, err := l.PrepareStart(nodes[0]); err == nil || !strings.Contains(err.Error(), "read backing file") {
		t.Fatalf("accepted a truncated qcow2 header: %v", err)
	}
}

func TestRebootChecksCachedBaseBeforeStop(t *testing.T) {
	for _, damage := range []string{"empty", "invalid", "truncated", "backed", "wrong capacity"} {
		t.Run(damage, func(t *testing.T) {
			config, nodes := preparedStartFixture(t)
			node := nodes[0]
			store := state.Store{Root: config.Deployment.Root}
			base := filepath.Join(store.Root, "images", image.CacheFile("u24", "test", "arm64", ""))
			if err := os.Rename(base, base+".original"); err != nil {
				t.Fatal(err)
			}
			switch damage {
			case "empty", "invalid":
				var content []byte
				if damage == "invalid" {
					content = make([]byte, 4096)
				}
				if err := os.WriteFile(base, content, 0400); err != nil {
					t.Fatal(err)
				}
			case "backed":
				writeBootOverlay(t, base, base+".original")
			case "truncated":
				writeStandaloneDisk(t, base, node.Image.VirtualSize)
				if err := os.Truncate(base, 32); err != nil {
					t.Fatal(err)
				}
			case "wrong capacity":
				writeStandaloneDisk(t, base, node.Image.VirtualSize*2)
			}
			if err := preflightReboot(store, []string{node.Node}); err == nil || !strings.Contains(err.Error(), "base image") {
				t.Fatalf("unsafe base accepted before stop: %v", err)
			}
			lifecycle := nativeLifecycle{Deployment: config.Deployment}
			if _, err := lifecycle.PrepareStart(node); err == nil || !strings.Contains(err.Error(), "base image") {
				t.Fatalf("unsafe base accepted before start: %v", err)
			}
		})
	}
}

func TestStartChecksStandaloneDataDisk(t *testing.T) {
	config, nodes := preparedStartFixture(t)
	l := nativeLifecycle{Deployment: config.Deployment}
	if _, err := l.PrepareStart(nodes[0]); err != nil {
		t.Fatalf("rejected standalone data disk: %v", err)
	}

	data := nodes[0].DataDisks[0].Path
	writeStandaloneDisk(t, data, nodes[0].DataDisks[0].Size*2)
	if _, err := l.PrepareStart(nodes[0]); err == nil || !strings.Contains(err.Error(), "virtual size") {
		t.Fatalf("accepted a different data disk capacity: %v", err)
	}
	writeBootOverlay(t, data, filepath.Join(config.Deployment.Root, "foreign-base.qcow2"))
	if _, err := l.PrepareStart(nodes[0]); err == nil || !strings.Contains(err.Error(), "data disk") {
		t.Fatalf("accepted data disk with external backing: %v", err)
	}

	invalid := make([]byte, 32)
	copy(invalid, "not qcow2")
	if err := os.WriteFile(data, invalid, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.PrepareStart(nodes[0]); err == nil || !strings.Contains(err.Error(), "invalid qcow2 header") {
		t.Fatalf("accepted invalid data disk header: %v", err)
	}
}

func TestRebootChecksNextBootBeforeStop(t *testing.T) {
	for _, command := range []string{"restart", "reload", "resize"} {
		t.Run(command, func(t *testing.T) {
			config, nodes := preparedStartFixture(t)
			t.Setenv("BARN_HOME", config.Deployment.Root)
			store := state.Store{Root: config.Deployment.Root}
			d, err := store.ReadDeployment()
			if err != nil {
				t.Fatal(err)
			}
			node := nodes[0]
			// Reaching Stop would instead fail on the missing process ID.
			node.Phase = state.Running
			node.PendingInvocation = node.Invocation
			node.PendingInvocation.Args = slices.Clone(node.Invocation.Args)
			for i, arg := range node.PendingInvocation.Args {
				node.PendingInvocation.Args[i] = strings.ReplaceAll(arg, node.RootDisk, nodes[1].RootDisk)
			}
			if err := store.WriteNode(node); err != nil {
				t.Fatal(err)
			}
			m := privateShareCapabilityManager(t, config, &rejectingPrivateShareRunner{})
			switch command {
			case "resize":
				desired := d.Resolved.Nodes[0]
				desired.CPUs++
				_, err = m.resizeOffline(t.Context(), desired)
			case "reload":
				_, err = m.Reload(t.Context(), d.Resolved)
			default:
				_, err = m.Restart(t.Context())
			}
			if err == nil || !strings.Contains(err.Error(), "disk attachments") {
				t.Fatalf("missed bad next-boot disk before stop: %v", err)
			}
		})
	}
}

func TestRebootCannotStopAnotherHomeAfterPreflight(t *testing.T) {
	for _, command := range []string{"restart", "reload"} {
		t.Run(command, func(t *testing.T) {
			config, _ := preparedStartFixture(t)
			alias, other := filepath.Join(t.TempDir(), "current"), t.TempDir()
			if err := os.Symlink(config.Deployment.Root, alias); err != nil {
				t.Fatal(err)
			}
			t.Setenv("BARN_HOME", alias)
			d, err := (state.Store{Root: config.Deployment.Root}).ReadDeployment()
			if err != nil {
				t.Fatal(err)
			}
			m := privateShareCapabilityManager(t, config, &rejectingPrivateShareRunner{})
			profile := m.nativeProfileFn
			m.nativeProfileFn = func() (platform.Profile, error) {
				if err := os.Remove(alias); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(other, alias); err != nil {
					t.Fatal(err)
				}
				return profile()
			}
			if command == "reload" {
				_, err = m.Reload(t.Context(), d.Resolved)
			} else {
				_, err = m.Restart(t.Context())
			}
			if _, statErr := os.Lstat(deploymentLockPath(other)); !os.IsNotExist(statErr) {
				t.Fatalf("attempted to stop the replacement deployment: %v", err)
			}
			if err == nil || !strings.Contains(err.Error(), "home changed") {
				t.Fatalf("home change was not reported: %v", err)
			}
		})
	}
}

func TestStartChecksMovedHomeBeforeLaunching(t *testing.T) {
	config, nodes := preparedStartFixture(t)
	other, _ := preparedStartFixture(t)
	old := config.Deployment.Root
	l := nativeLifecycle{Deployment: deploymentInfo{Root: moveHomeBehindSymlink(t, old)}}
	prepared, err := l.PrepareStart(nodes[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other.Deployment.Root, old); err != nil {
		t.Fatal(err)
	}
	if _, err := l.PrepareStart(nodes[0]); err == nil {
		t.Fatal("accepted another deployment's disks")
	}
	if _, err := l.Start(t.Context(), prepared); err == nil || !strings.Contains(err.Error(), "root.qcow2") {
		t.Fatalf("missed home change between preparation and launch: %v", err)
	}
}

func TestStartRejectsLinkedDiskAndForeignPendingInvocation(t *testing.T) {
	config, nodes := preparedStartFixture(t)
	l := nativeLifecycle{Deployment: config.Deployment}
	node := nodes[0]
	node.PendingInvocation = node.Invocation
	node.PendingInvocation.Args = slices.Clone(node.Invocation.Args)
	for i, arg := range node.PendingInvocation.Args {
		node.PendingInvocation.Args[i] = strings.ReplaceAll(arg, node.RootDisk, nodes[1].RootDisk)
	}
	if _, err := l.PrepareStart(node); err == nil || !strings.Contains(err.Error(), "disk attachments") {
		t.Fatalf("wrong next boot disk: %v", err)
	}
	disk := node.DataDisks[0].Path
	if err := os.Rename(disk, disk+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(disk+".moved", disk); err != nil {
		t.Fatal(err)
	}
	if _, err := l.PrepareStart(nodes[0]); err == nil {
		t.Fatal("accepted a symlink below the node directory")
	}
}

func TestStartPreparedParallelSuccess(t *testing.T) {
	config, nodes := preparedStartFixture(t)
	store := state.Store{Root: config.Deployment.Root}
	for _, node := range nodes {
		node.ResizeIncomplete = true
		if err := store.WriteNode(node); err != nil {
			t.Fatal(err)
		}
	}
	fake := &fakeNodeLifecycle{failStart: map[string]bool{}, failReady: map[string]bool{}}
	config.Lifecycle = fake
	outcomes, err := startPrepared(context.Background(), config)
	if err != nil || len(readyNames(outcomes)) != 2 || len(runningNames(outcomes)) != 2 {
		t.Fatalf("start outcomes=%#v err=%v", outcomes, err)
	}
	if fake.maxActive < 2 {
		t.Fatalf("nodes did not start concurrently: max=%d", fake.maxActive)
	}
	for _, name := range config.Nodes {
		node, err := store.ReadNode(name)
		if err != nil || node.Phase != state.Running || node.Process.PID == 0 || node.ResizeIncomplete {
			t.Fatalf("running state %s = %#v, %v", name, node, err)
		}
	}
}

func TestStartPreparedPreservesRunningPeerOnReadinessFailure(t *testing.T) {
	config, _ := preparedStartFixture(t)
	fake := &fakeNodeLifecycle{failStart: map[string]bool{}, failReady: map[string]bool{"node-1": true}}
	config.Lifecycle = fake
	outcomes, err := startPrepared(context.Background(), config)
	if err != nil || len(runningNames(outcomes)) != 2 || len(readyNames(outcomes)) != 1 || outcomes[1].Error == "" {
		t.Fatalf("partial readiness outcomes=%#v err=%v", outcomes, err)
	}
	store := state.Store{Root: config.Deployment.Root}
	for _, name := range config.Nodes {
		node, err := store.ReadNode(name)
		if err != nil || node.Phase != state.Running {
			t.Fatalf("readiness failure incorrectly stopped peer/node %s: %#v, %v", name, node, err)
		}
	}
}

func TestStartPreparedRechecksRunningNodesWithoutRestart(t *testing.T) {
	config, _ := preparedStartFixture(t)
	started := &fakeNodeLifecycle{failStart: map[string]bool{}, failReady: map[string]bool{}}
	config.Lifecycle = started
	config.NoWait = true
	if _, err := startPrepared(context.Background(), config); err != nil {
		t.Fatal(err)
	}
	// Every Start call would now fail, so a running node must only be rechecked.
	recheck := &fakeNodeLifecycle{failStart: map[string]bool{"meta": true, "node-1": true}, failReady: map[string]bool{"node-1": true}}
	config.Lifecycle = recheck
	config.NoWait = false
	outcomes, err := startPrepared(context.Background(), config)
	if err != nil || len(runningNames(outcomes)) != 2 || len(readyNames(outcomes)) != 1 || outcomes[1].Error == "" {
		t.Fatalf("running readiness outcomes=%#v err=%v", outcomes, err)
	}
	recheck.mu.Lock()
	waitCalls := recheck.waitCalls
	recheck.mu.Unlock()
	if waitCalls != 2 {
		t.Fatalf("running readiness calls = %d, want 2", waitCalls)
	}
	store := state.Store{Root: config.Deployment.Root}
	for _, name := range config.Nodes {
		node, err := store.ReadNode(name)
		if err != nil || node.Phase != state.Running {
			t.Fatalf("recheck changed node %s state: %#v, %v", name, node, err)
		}
	}
}

func TestStartPreparedLeavesFailedStartRecorded(t *testing.T) {
	config, _ := preparedStartFixture(t)
	fake := &fakeNodeLifecycle{failStart: map[string]bool{"node-1": true}, failReady: map[string]bool{}}
	config.Lifecycle = fake
	outcomes, err := startPrepared(context.Background(), config)
	if err != nil || len(runningNames(outcomes)) != 1 || outcomes[1].Error == "" {
		t.Fatalf("partial start outcomes=%#v err=%v", outcomes, err)
	}
	store := state.Store{Root: config.Deployment.Root}
	meta, metaErr := store.ReadNode("meta")
	if metaErr != nil || meta.Phase != state.Running {
		t.Fatalf("successful peer not running: %#v, %v", meta, metaErr)
	}
	failed, failedErr := store.ReadNode("node-1")
	if failedErr != nil || failed.Phase != state.Starting || failed.Process != (state.ProcessIdentity{}) {
		t.Fatalf("failed start not left in starting phase: %#v, %v", failed, failedErr)
	}
}

func TestStartPreparedCompensatesRunningStateWriteFailure(t *testing.T) {
	config, _ := preparedStartFixture(t)
	config.Nodes = []string{"node-1"}
	statePath := filepath.Join(config.Deployment.Root, "nodes", "node-1", "state.json")
	fake := &fakeNodeLifecycle{failStart: map[string]bool{}, failReady: map[string]bool{}}
	fake.beforeReturn = func(state.NodeState) {
		if err := os.Remove(statePath); err != nil {
			t.Errorf("remove state fixture: %v", err)
			return
		}
		if err := os.Mkdir(statePath, 0o700); err != nil {
			t.Errorf("replace state with directory: %v", err)
		}
	}
	config.Lifecycle = fake
	outcomes, err := startPrepared(context.Background(), config)
	if err != nil || len(outcomes) != 1 || outcomes[0].Error == "" {
		t.Fatalf("write-failure outcomes=%#v err=%v", outcomes, err)
	}
	if !strings.Contains(outcomes[0].Error, "persist running state for node-1") || !strings.Contains(outcomes[0].Error, "compensation stopped QEMU") {
		t.Fatalf("write-failure message = %q", outcomes[0].Error)
	}
	fake.mu.Lock()
	abortCalls := append([]string(nil), fake.abortCalls...)
	fake.mu.Unlock()
	if len(abortCalls) != 1 || abortCalls[0] != "node-1" {
		t.Fatalf("abort calls = %v", abortCalls)
	}
}

type bootstrapFailureLifecycle struct{ fakeNodeLifecycle }

func (*bootstrapFailureLifecycle) WaitReady(context.Context, state.NodeState, time.Duration) ([]state.GuestWarning, error) {
	return nil, &vm.BootstrapError{Stage: "data-disks", ExitStatus: 1, Detail: "fixture disk failure"}
}
func TestBootstrapFailureKeepsRunningGuestAndRecoveryClassification(t *testing.T) {
	config, _ := preparedStartFixture(t)
	config.Lifecycle = &bootstrapFailureLifecycle{}
	outcomes, err := startPrepared(context.Background(), config)
	if err != nil || len(outcomes) != 2 {
		t.Fatalf("outcomes=%+v, err=%v", outcomes, err)
	}
	for _, outcome := range outcomes {
		if !outcome.Running || outcome.Ready || !outcome.BootstrapFailed {
			t.Fatalf("lost usable guest or failure classification: %+v", outcome)
		}
	}
	for _, failure := range startFailures(outcomes) {
		if failure.Stage != "bootstrap" {
			t.Fatalf("wrong recovery stage: %+v", failure)
		}
	}
}

func TestPrepareStartUpgradesLegacyRTCAndNetworkOnNextBoot(t *testing.T) {
	config, nodes := preparedStartFixture(t)
	l := nativeLifecycle{Deployment: config.Deployment}
	for _, pending := range []bool{false, true} {
		node := nodes[0]
		legacy := node.Invocation
		i := slices.Index(legacy.Args, "-rtc")
		if i < 0 {
			t.Fatal("new VM missing RTC policy")
		}
		legacy.Args = slices.Delete(slices.Clone(legacy.Args), i, i+2)
		for i := range legacy.Args {
			legacy.Args[i] = strings.TrimSuffix(legacy.Args[i], ",romfile=")
		}
		before := slices.Clone(legacy.Args)
		node.Invocation = legacy
		if pending {
			node.PendingInvocation = legacy
			node.PendingInvocation.Binary = "/qemu/next-boot"
		}
		next, err := l.PrepareStart(node)
		if err != nil {
			t.Fatal(err)
		}
		if next.PendingInvocation.Binary != "" || pending && next.Invocation.Binary != "/qemu/next-boot" || invocationOption(next.Invocation.Args, "-rtc") != "base=utc,clock=host" {
			t.Fatalf("pending=%t: wrong next boot argv: %v", pending, next.Invocation)
		}
		if !slices.ContainsFunc(next.Invocation.Args, func(a string) bool {
			return strings.HasPrefix(a, "virtio-net-pci,netdev=mgmt,") && strings.HasSuffix(a, ",romfile=")
		}) {
			t.Fatalf("network ROM still required for old node: %v", next.Invocation.Args)
		}
		if !slices.Equal(before, node.Invocation.Args) || slices.Contains(node.Invocation.Args, "-rtc") {
			t.Fatal("changed recorded process identity before start")
		}
	}
}
