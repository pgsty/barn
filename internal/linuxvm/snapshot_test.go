package linuxvm

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pgsty/barn/internal/disk"
	"github.com/pgsty/barn/internal/execx"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/image"
	"github.com/pgsty/barn/internal/openssh"
	"github.com/pgsty/barn/internal/qmp"
	"github.com/pgsty/barn/internal/snapshot"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/timesync"
)

type snapshotInspector struct{ base string }

func (r snapshotInspector) Run(_ context.Context, binary string, args ...string) (execx.Result, error) {
	if binary == "ssh-keygen" { // Removing host aliases during purge.
		return execx.Result{}, nil
	}
	info := disk.Info{Format: "qcow2", VirtualSize: 4 * spec.GiB}
	switch args[0] {
	case "info":
		if filepath.Base(args[len(args)-1]) == "root.qcow2" {
			info.VirtualSize = 8 * spec.GiB
			info.BackingFilenameFormat = "qcow2"
			info.BackingFilename = r.base
			info.FullBackingFilename = r.base
		}
	case "check":
		return execx.Result{Stdout: []byte("{}")}, nil
	default:
		return execx.Result{}, errors.New("unexpected qemu-img write")
	}
	raw, err := json.Marshal(info)
	return execx.Result{Stdout: raw}, err
}

func snapshotFixture(t *testing.T) (Manager, state.Store, spec.Resolved) {
	t.Helper()
	d, c, o := commitFixture(t, &fakePrivateDisks{})
	r, err := commitPrepared(d, c, o, "snapshot-test")
	if err != nil {
		t.Fatal(err)
	}
	store := state.Store{Root: d.Root}
	t.Setenv("BARN_HOME", d.Root)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	writeRecoveryKeys(t, d.Root)
	if err := os.MkdirAll(filepath.Join(d.Root, "locks"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{state.AllocatorLockPath(d.Root), deploymentLockPath(d.Root)} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	k := filepath.Join(d.Root, "keys")
	pub, err := os.ReadFile(filepath.Join(k, "id_ed25519.pub"))
	if err != nil {
		t.Fatal(err)
	}
	home, err := identity.NewUUID()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.Root, ".barn-home-id"), []byte(home), 0600); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(d.Root, "images", image.CacheFile("u24", "test", "arm64", ""))
	if err := os.MkdirAll(filepath.Dir(base), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(base, []byte("test base"), 0400); err != nil {
		t.Fatal(err)
	}
	var hosts string
	for _, node := range r.Nodes {
		if err := finalizePrepared(d, node.Node); err != nil {
			t.Fatal(err)
		}
		node.Phase = state.Stopped
		node.Image.Digest = fsutil.SHA256Bytes([]byte("test base"))
		hosts += openssh.HostKeyAlias(node.VMUUID) + " " + strings.TrimSpace(string(pub)) + "\n"
		if err := store.WriteNode(node); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(k, "known_hosts"), []byte(hosts), 0600); err != nil {
		t.Fatal(err)
	}
	return Manager{DataRoot: d.Root, execRunner: snapshotInspector{base}, lookPathFn: func(s string) (string, error) { return s, nil }}, store, c.Resolved
}

func TestLiveSnapshotDisksAfterMovingHome(t *testing.T) {
	root := t.TempDir()
	target := moveHomeBehindSymlink(t, root)
	base := filepath.Join("images", "u24", "base.qcow2")
	file := snapshot.File{Node: "meta", Name: "root.qcow2", Role: "root", Path: "nodes/meta/root.qcow2", Size: 8 * spec.GiB}
	block := qmp.Block{Node: "root", File: filepath.Join(root, file.Path), Format: "qcow2"}
	block.Image.Size, block.Image.Backing = file.Size, filepath.Join(root, base)
	plan := snapshotPlan{Store: snapshot.Store{Root: target}, sources: map[string]string{}}
	match := func() error {
		return plan.matchLiveDisks([]qmp.Block{block}, []snapshot.File{file}, filepath.Join(target, base))
	}
	if err := match(); err != nil || plan.sources[file.Path] != "root" {
		t.Fatalf("live disk match: %v, %v", plan.sources, err)
	}
	block.Image.Backing = filepath.Join(t.TempDir(), base)
	if err := match(); err == nil {
		t.Fatal("foreign backing file accepted")
	}
}

func TestSnapshotAcrossMovedHome(t *testing.T) {
	m, store, _ := snapshotFixture(t)
	m.Nodes = []string{"meta"}
	ctx := t.Context()
	before, err := m.Snapshot(ctx, SnapshotOptions{Action: "save", Name: "before"})
	if err != nil {
		t.Fatal(err)
	}
	target := moveHomeBehindSymlink(t, store.Root)
	m.Nodes = nil
	if _, err := m.Snapshot(ctx, SnapshotOptions{Action: "verify", Name: "before"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Snapshot(ctx, SnapshotOptions{Action: "save", Name: "after"}); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(target, "nodes", "meta", "root.qcow2")
	if err := os.WriteFile(disk, []byte("new contents"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Snapshot(ctx, SnapshotOptions{Action: "restore", Name: "before"}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(disk); err != nil || string(got) != "fake-qcow2" {
		t.Fatalf("restored root = %q, %v", got, err)
	}
	m.execRunner = snapshotInspector{filepath.Join(t.TempDir(), filepath.Base(before.Nodes[0].Base))}
	if _, err := m.Snapshot(ctx, SnapshotOptions{Action: "verify", Name: "before"}); err == nil {
		t.Fatal("accepted a backing file from another directory")
	}
}

func TestSnapshotOfflineRoundTripAndGuards(t *testing.T) {
	m, store, resolved := snapshotFixture(t)
	ctx := t.Context()
	save := SnapshotOptions{Action: "save", Name: "baseline", DryRun: true}
	preview, err := m.Snapshot(ctx, save)
	if err != nil || len(preview.Nodes) != 2 {
		t.Fatalf("preview: %v (%d)", err, len(preview.Nodes))
	}
	if _, err := os.Stat(filepath.Join(store.Root, "snapshots")); !os.IsNotExist(err) {
		t.Fatal("dry run made snapshots")
	}
	save.DryRun = false
	saved, err := m.Snapshot(ctx, save)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Bytes == 0 || len(saved.Files) < 5 || saved.Scope != "all" {
		t.Fatal("incomplete snapshot")
	}
	if _, err = m.Snapshot(ctx, save); err == nil {
		t.Fatal("duplicate name accepted")
	}
	if _, err = m.Destroy(ctx); err == nil || !strings.Contains(err.Error(), "baseline") {
		t.Fatalf("destroy: %v", err)
	}
	larger := cloneResolved(resolved)
	larger.Nodes[0].RootDisk += spec.GiB
	if _, err = m.Resize(ctx, larger); err == nil || !strings.Contains(err.Error(), "baseline") {
		t.Fatalf("root growth: %v", err)
	}
	more := cloneResolved(resolved)
	more.Nodes = append(more.Nodes, spec.Node{Name: "new"})
	if err := guardSnapshotCreate(store.Root, more, []string{"new"}); err == nil {
		t.Fatal("full snapshot allowed a membership change")
	}
	if err := CheckImageCacheInUse(store.Root)(ctx, image.Entry{SHA256: saved.Nodes[0].Image.Digest}, "", nil); err == nil || !strings.Contains(err.Error(), "snapshot") {
		t.Fatalf("image reference: %v", err)
	}
	restore := SnapshotOptions{Action: "restore", Name: "baseline", DryRun: true}
	plan, err := m.Snapshot(ctx, restore)
	if err != nil {
		t.Fatal(err)
	}
	node, err := store.ReadNode("meta")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(node.RootDisk, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	restore.DryRun = false
	restore.ExpectPlan = plan.PlanHash
	if _, err = m.Snapshot(ctx, restore); err == nil || !strings.Contains(err.Error(), "preview") {
		t.Fatalf("stale plan: %v", err)
	}
	restore.ExpectPlan = ""
	for range 2 {
		if err := os.WriteFile(node.DataDisks[0].Path, []byte("changed again"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err = m.Snapshot(ctx, restore); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{node.RootDisk, node.DataDisks[0].Path} {
			contents, err := os.ReadFile(path)
			if err != nil || string(contents) != "fake-qcow2" {
				t.Fatalf("restore %s: %q %v", path, contents, err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(store.Root, "keys", "known_hosts"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Snapshot(ctx, restore); err == nil {
		t.Fatal("restore without host trust")
	}
	del := SnapshotOptions{Action: "delete", Name: "baseline"}
	if _, err = m.Snapshot(ctx, del); err != nil {
		t.Fatal(err)
	}
	if err := guardSnapshotNodes(store.Root, nil); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotRejectsChangedInputs(t *testing.T) {
	m, store, _ := snapshotFixture(t)
	m.Nodes = []string{"meta"}
	saved, err := m.Snapshot(t.Context(), SnapshotOptions{Action: "save", Name: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if saved.Scope != "group" || len(saved.Nodes) != 1 {
		t.Fatal("wrong selection")
	}
	if err := guardSnapshotNodes(store.Root, nodeNameSet([]string{"node-1"})); err != nil {
		t.Fatal(err)
	}
	active := filepath.Join(store.Root, saved.Files[0].Path)
	if err := os.WriteFile(active, []byte("current"), 0600); err != nil {
		t.Fatal(err)
	}
	m.Nodes = nil
	restore := SnapshotOptions{Action: "restore", Name: "s"}
	tests := []string{saved.Nodes[0].Base, filepath.Join((snapshot.Store{Root: store.Root}).Saved(saved.ID), saved.Files[0].Relative())}
	for _, file := range tests {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.Chmod(file, 0600); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(file, []byte(strings.Repeat("x", len(data))), 0600); err != nil {
			t.Fatal(err)
		}
		if err = os.Chmod(file, 0400); err != nil {
			t.Fatal(err)
		}
		if _, err = m.Snapshot(t.Context(), restore); err == nil || !strings.Contains(err.Error(), "SHA-256") {
			t.Fatalf("corrupt %s: %v", file, err)
		}
		if err = os.Chmod(file, 0600); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
		if err = os.Chmod(file, 0400); err != nil {
			t.Fatal(err)
		}
	}
	n, err := store.ReadNode("meta")
	if err != nil {
		t.Fatal(err)
	}
	n.Generation++
	if err = store.WriteNode(n); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Snapshot(t.Context(), restore); err == nil {
		t.Fatal("wrong generation accepted")
	}
	contents, err := os.ReadFile(active)
	if err != nil || string(contents) != "current" {
		t.Fatalf("active root overwritten: %s %v", contents, err)
	}
}

type snapshotGuest struct {
	marker string
}

func (g snapshotGuest) Run(_ context.Context, binary string, args ...string) (execx.Result, error) {
	if binary != "ssh" || !strings.Contains(args[len(args)-1], "sync -f /var/lib/barn/ready.json && cat /var/lib/barn/ready.json") {
		return execx.Result{}, errors.New("guest marker must be flushed before being read")
	}
	return execx.Result{Stdout: []byte(g.marker)}, nil
}

func TestSnapshotFlushesGuestMarkerAndRequiresMatchingIdentity(t *testing.T) {
	p := snapshotPlan{Store: snapshot.Store{Root: t.TempDir()}, sshUser: "dba", sshPath: "ssh"}
	n := state.NodeState{Node: "meta", VMUUID: "vm", SSHPort: 12345, Generation: 1, SpecHash: "resized", GuestSpecHash: "original"}
	for _, tc := range []struct {
		marker string
		ok     bool
	}{
		{"", false},
		{`{"node":"meta","generation":1,"spec_hash":"resized"}`, false},
		{`{"node":"meta","generation":2,"spec_hash":"original"}`, false},
		{`{"node":"meta","generation":1,"spec_hash":"original"}`, true},
	} {
		err := p.syncReady(t.Context(), Manager{execRunner: snapshotGuest{tc.marker}}, n)
		if (err == nil) != tc.ok {
			t.Fatalf("marker %s: %v", tc.marker, err)
		}
	}
}

func TestSnapshotPersistentRestoreRequiresSeparateConsent(t *testing.T) {
	m, store, _ := snapshotFixture(t)
	applied, err := store.ReadDeployment()
	if err != nil {
		t.Fatal(err)
	}
	n, err := store.ReadNode("meta")
	if err != nil {
		t.Fatal(err)
	}
	for i, def := range applied.Resolved.Nodes {
		if def.Name == n.Node {
			applied.Resolved.Nodes[i].Disks[0].Persistent = true
		}
	}
	n.DataDisks[0].Persistent = true
	n.SpecHash, err = spec.NodeHash(applied.Resolved, n.Node)
	if err != nil {
		t.Fatal(err)
	}
	applied.SpecHash, err = spec.Hash(applied.Resolved)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteDeployment(applied); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteNode(n); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	m.Nodes = []string{n.Node}
	saved, err := m.Snapshot(ctx, SnapshotOptions{Action: "save", Name: "db"})
	if err != nil || saved.Persistent != 1 {
		t.Fatalf("save persistent: %v", err)
	}
	m.Nodes = nil
	for _, path := range []string{n.RootDisk, n.DataDisks[0].Path} {
		if err := os.WriteFile(path, []byte("new"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	o := SnapshotOptions{Action: "restore", Name: "db", DryRun: true}
	plan, err := m.Snapshot(ctx, o)
	if err != nil || plan.PlanHash == "" {
		t.Fatalf("plan: %v", err)
	}
	o.DryRun, o.ExpectPlan = false, plan.PlanHash
	if _, err = m.Snapshot(ctx, o); err == nil || !strings.Contains(err.Error(), "--restore-persistent") {
		t.Fatalf("missing consent: %v", err)
	}
	for _, path := range []string{n.RootDisk, n.DataDisks[0].Path} {
		if data, err := os.ReadFile(path); err != nil || string(data) != "new" {
			t.Fatalf("unconfirmed overwrite of %s: %v", path, err)
		}
	}
	o.RestorePersistent = true
	if _, err = m.Snapshot(ctx, o); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(n.DataDisks[0].Path); err != nil || string(data) != "fake-qcow2" {
		t.Fatalf("persistent data: %s %v", data, err)
	}
}

func TestSnapshotDeletionBindsManifestAndPurgePreview(t *testing.T) {
	m, store, resolved := snapshotFixture(t)
	ctx := t.Context()
	save := SnapshotOptions{Action: "save", Name: "db"}
	saved, err := m.Snapshot(ctx, save)
	if err != nil {
		t.Fatal(err)
	}
	del := SnapshotOptions{Action: "delete", Name: "db", DryRun: true}
	plan, err := m.Snapshot(ctx, del)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.PreviewRemoval(ctx, &resolved); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m.SnapshotRemovalNote(), "db") {
		t.Fatal("purge preview missing snapshot")
	}
	s := snapshot.Store{Root: store.Root}
	path := filepath.Join(s.Saved(saved.ID), "manifest.json")
	if err := fsutil.WriteJSONAtomic(path, saved.Manifest, 0600); err != nil {
		t.Fatal(err)
	}
	del.DryRun, del.ExpectPlan = false, plan.PlanHash
	if _, err = m.Snapshot(ctx, del); err == nil || !strings.Contains(err.Error(), "preview") {
		t.Fatalf("replaced manifest: %v", err)
	}
	if _, err = m.DestroyWithDisks(ctx, true); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("stale purge: %v", err)
	}
	if err := m.PreviewRemoval(ctx, &resolved); err != nil {
		t.Fatal(err)
	}
	if _, err = m.DestroyWithDisks(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(s.Dir()); !os.IsNotExist(err) {
		t.Fatalf("snapshots still present: %v", err)
	}
}

func TestSnapshotValidatesNextBootAndOfflineStorage(t *testing.T) {
	m, store, _ := snapshotFixture(t)
	m.Nodes = []string{"meta"}
	node, err := store.ReadNode("meta")
	if err != nil {
		t.Fatal(err)
	}
	wrong := node.Invocation
	wrong.Args = append([]string{}, node.Invocation.Args...)
	for i, arg := range wrong.Args {
		wrong.Args[i] = strings.ReplaceAll(arg, node.DataDisks[0].Path, node.RootDisk)
	}
	for _, next := range []bool{false, true} {
		bad := node
		if next {
			bad.PendingInvocation = wrong
		} else {
			bad.Invocation = wrong
		}
		if err := store.WriteNode(bad); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Snapshot(t.Context(), SnapshotOptions{Action: "save", Name: "unsafe", DryRun: true}); err == nil || !strings.Contains(err.Error(), "QEMU disk attachments") {
			t.Fatalf("next=%t, wrong disk accepted: %v", next, err)
		}
	}
}

func TestRestoreRequiresFreshClockVerificationForSelectedVMOnly(t *testing.T) {
	m, store, _ := snapshotFixture(t)
	ctx := t.Context()
	m.Nodes = []string{"meta"}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	saved, err := m.Snapshot(ctx, SnapshotOptions{Action: "save", Name: "clock"})
	if err != nil {
		t.Fatal(err)
	}
	m.Nodes = nil
	stale := clockRecord{UUID: saved.Nodes[0].UUID, Conflict: true, MonotonicNS: 12345, AdjustedAt: time.Now().UTC()}
	peer := clockRecord{UUID: "other", Conflict: true, MonotonicNS: 23456}
	if err := fsutil.WriteJSONAtomic(filepath.Join(store.Root, "time-sync.json"), map[string]clockRecord{"meta": stale, "node-1": peer}, 0600); err != nil {
		t.Fatal(err)
	}
	if err := saveLastTimeRun(store.Root, TimeRun{TimeReport: TimeReport{Nodes: []TimeNode{{Name: "meta"}, {Name: "node-1"}}}}); err != nil {
		t.Fatal(err)
	}
	for _, preview := range []bool{true, false} {
		if _, err = m.Snapshot(ctx, SnapshotOptions{Action: "restore", Name: "clock", DryRun: preview}); err != nil {
			t.Fatal(err)
		}
		records, err := readClockRecords(store.Root)
		if err != nil {
			t.Fatal(err)
		}
		want := clockRecord{UUID: stale.UUID, RestorePending: true}
		if preview {
			want = stale
		}
		if records["node-1"] != peer || records["meta"] != want {
			t.Fatalf("preview=%v clock records: %+v", preview, records)
		}
	}
	last, err := ReadLastTimeRun(store.Root)
	if err != nil || last == nil || len(last.Nodes) != 1 || last.Nodes[0].Name != "node-1" {
		t.Fatalf("stale or lost time samples: %+v %v", last, err)
	}
	if _, err := m.Time(ctx, timesync.Options{Sync: true, Automatic: true}); err != nil {
		t.Fatal(err)
	}
	records, err := readClockRecords(store.Root)
	if err != nil || !records["meta"].RestorePending {
		t.Fatalf("skipping stopped clock consumed marker: %v %v", records, err)
	}
}

func TestRestorePreservesCurrentComputeAllocation(t *testing.T) {
	m, store, original := snapshotFixture(t)
	m.Nodes = []string{"meta"}
	if _, err := m.Snapshot(t.Context(), SnapshotOptions{Action: "save", Name: "base"}); err != nil {
		t.Fatal(err)
	}
	for _, dimension := range []string{"cpu", "memory", "original"} {
		larger := cloneResolved(original)
		for i, n := range larger.Nodes {
			if n.Name != "meta" {
				continue
			}
			switch dimension {
			case "cpu":
				larger.Nodes[i].CPUs++
			case "memory":
				larger.Nodes[i].Memory += spec.GiB
			}
		}
		if _, err := m.Resize(t.Context(), larger); err != nil {
			t.Fatalf("resize %s: %v", dimension, err)
		}
		before, err := store.ReadNode("meta")
		if err != nil {
			t.Fatal(err)
		}
		restore := m
		restore.Nodes = nil
		for _, dry := range []bool{true, false} {
			if _, err := restore.Snapshot(t.Context(), SnapshotOptions{Action: "restore", Name: "base", DryRun: dry}); err != nil {
				t.Fatalf("restore %s (preview=%t): %v", dimension, dry, err)
			}
		}
		after, err := store.ReadNode("meta")
		if err != nil || after.SpecHash != before.SpecHash || !slices.Equal(before.Invocation.Args, after.Invocation.Args) {
			t.Fatalf("%s: restore changed current allocation: %v", dimension, err)
		}
	}
	now, _ := snapshotSpecHash(original, "meta")
	for i := range original.Nodes {
		if original.Nodes[i].Name == "meta" {
			original.Nodes[i].Address = "10.10.10.198"
		}
	}
	other, err := snapshotSpecHash(original, "meta")
	if err != nil || now == other {
		t.Fatalf("non-compute changes must invalidate compatibility: %v", err)
	}
}

func TestRestorePreservesInvalidTimeHistory(t *testing.T) {
	for _, name := range []string{"time-sync.json", "time-last.json"} {
		t.Run(name, func(t *testing.T) {
			m, store, _ := snapshotFixture(t)
			if _, err := m.Snapshot(t.Context(), SnapshotOptions{Action: "save", Name: "base"}); err != nil {
				t.Fatal(err)
			}
			input := filepath.Join(store.Root, name)
			if err := os.WriteFile(input, []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
			opts := SnapshotOptions{Action: "restore", Name: "base", DryRun: true}
			if _, err := m.Snapshot(t.Context(), opts); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(input); err != nil || string(data) != "{" {
				t.Fatalf("preview changed %s: %v", name, err)
			}
			opts.DryRun = false
			restored, err := m.Snapshot(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(input + ".invalid-" + restored.OperationID); err != nil || string(data) != "{" {
				t.Fatalf("lost invalid history: %v", err)
			}
			records, err := readClockRecords(store.Root)
			if err != nil || !records["meta"].RestorePending {
				t.Fatalf("lost clock marker: %v", err)
			}
			if err := checkSnapshotPending(store.Root); err != nil {
				t.Fatal(err)
			}
			if _, err := m.Status(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRestoreRefusesUnsafeAuxiliaryFilesBeforeSwitch(t *testing.T) {
	m, store, _ := snapshotFixture(t)
	if _, err := m.Snapshot(t.Context(), SnapshotOptions{Action: "save", Name: "base"}); err != nil {
		t.Fatal(err)
	}
	node, err := store.ReadNode("meta")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(node.RootDisk, []byte("current"), 0600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"time-last.json", "time-sync.json", "guest-warnings"} {
		path := filepath.Join(store.Root, name)
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		for _, dry := range []bool{true, false} {
			if _, err := m.Snapshot(t.Context(), SnapshotOptions{Action: "restore", Name: "base", DryRun: dry}); err == nil {
				t.Fatalf("accepted unsafe %s", name)
			}
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := checkSnapshotPending(store.Root); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(node.RootDisk); err != nil || string(data) != "current" {
			t.Fatalf("active disk was switched: %v", err)
		}
		if data, err := os.ReadFile(target); err != nil || string(data) != "{}" {
			t.Fatalf("external target modified: %v", err)
		}
	}
}
