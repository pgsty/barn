package linuxvm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pgsty/barn/internal/snapshot"
	"github.com/pgsty/barn/internal/state"
)

func TestVerifySnapshotOnlineIsReadOnlyAndChecksData(t *testing.T) {
	m, store, _ := snapshotFixture(t)
	m.Nodes = []string{"meta"}
	saved, err := m.Snapshot(t.Context(), SnapshotOptions{Action: "save", Name: "base"})
	if err != nil {
		t.Fatal(err)
	}
	m.Nodes = nil
	n, err := store.ReadNode("meta")
	if err != nil {
		t.Fatal(err)
	}
	// No real runtime or QMP socket. Verification only inspects saved images.
	n.Phase = state.Running
	if err := store.WriteNode(n); err != nil {
		t.Fatal(err)
	}
	check := SnapshotOptions{Action: "verify", Name: "base"}
	report, err := m.Snapshot(t.Context(), check)
	if err != nil || len(report.Checks) != 1 || !report.Checks[0].Valid || report.Checks[0].Bytes != saved.Bytes {
		t.Fatalf("online verify: %+v %v", report.Checks, err)
	}
	if _, err = m.Snapshot(t.Context(), SnapshotOptions{Action: "restore", Name: "base", DryRun: true}); err == nil {
		t.Fatal("restore accepted a running guest")
	}
	if _, err = m.Snapshot(t.Context(), SnapshotOptions{Action: "quarantine", Name: saved.ID, DryRun: true}); err == nil {
		t.Fatal("accepted intact snapshot")
	}
	for _, p := range []string{saved.Nodes[0].Base, filepath.Join((snapshot.Store{Root: store.Root}).Saved(saved.ID), saved.Files[0].Relative())} {
		old, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.Chmod(p, 0600); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(p, []byte(strings.Repeat("x", len(old))), 0600); err != nil {
			t.Fatal(err)
		}
		if err = os.Chmod(p, 0400); err != nil {
			t.Fatal(err)
		}
		report, err = m.Snapshot(t.Context(), check)
		if err == nil || len(report.Checks) != 1 || report.Checks[0].Valid || !strings.Contains(report.Checks[0].Error, "SHA-256") {
			t.Fatalf("corruption missed for %s: %+v %v", p, report.Checks, err)
		}
		if err = os.Chmod(p, 0600); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(p, old, 0600); err != nil {
			t.Fatal(err)
		}
		if err = os.Chmod(p, 0400); err != nil {
			t.Fatal(err)
		}
	}
	after, err := store.ReadNode("meta")
	if err != nil || after.Phase != state.Running {
		t.Fatalf("verify changed runtime: %v", err)
	}
}

func TestSnapshotOneDamagedRecordDoesNotHideOthers(t *testing.T) {
	m, store, _ := snapshotFixture(t)
	ctx := t.Context()
	bad, err := m.Snapshot(ctx, SnapshotOptions{Action: "save", Name: "bad"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Snapshot(ctx, SnapshotOptions{Action: "save", Name: "healthy"}); err != nil {
		t.Fatal(err)
	}
	s := snapshot.Store{Root: store.Root}
	part := filepath.Join(s.Saved(bad.ID), bad.Files[0].Relative())
	if err = os.Chmod(part, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Truncate(part, 1); err != nil {
		t.Fatal(err)
	}
	partial, err := m.Snapshot(ctx, SnapshotOptions{Action: "list"})
	if err == nil || len(partial.Snapshots) != 1 || partial.Snapshots[0].Name != "healthy" {
		t.Fatalf("partial list: %v", err)
	}
	results, err := m.Snapshot(ctx, SnapshotOptions{Action: "verify", All: true})
	if err == nil || len(results.Checks) != 2 {
		t.Fatalf("missing per-snapshot result: %+v %v", results.Checks, err)
	}
	for _, row := range results.Checks {
		if row.Valid != (row.Name == "healthy") || !row.Valid && (row.ID != bad.ID || row.Error == "") {
			t.Fatalf("wrong outcome: %+v", row)
		}
	}
	for _, op := range []string{"show", "verify", "restore"} {
		if _, err = m.Snapshot(ctx, SnapshotOptions{Action: op, Name: "healthy"}); err != nil {
			t.Fatalf("%s blocked by damaged sibling: %v", op, err)
		}
	}
	if _, err = snapshotInventory(store.Root); err == nil {
		t.Fatal("partial inventory permitted deployment-wide changes")
	}
	q := SnapshotOptions{Action: "quarantine", Name: bad.ID, DryRun: true}
	plan, err := m.Snapshot(ctx, q)
	if err != nil || plan.PlanHash == "" || plan.Quarantined == "" {
		t.Fatalf("preview: %v", err)
	}
	if _, err = os.Lstat(filepath.Dir(plan.Quarantined)); !os.IsNotExist(err) {
		t.Fatal("dry run created destination")
	}
	if err = os.Truncate(part, 0); err != nil {
		t.Fatal(err)
	}
	q.DryRun, q.ExpectPlan = false, plan.PlanHash
	if _, err = m.Snapshot(ctx, q); err == nil {
		t.Fatal("stale confirmation accepted")
	}
	q.ExpectPlan = ""
	result, err := m.Snapshot(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(result.Quarantined, bad.Files[0].Relative())); err != nil {
		t.Fatalf("lost quarantined disk: %v", err)
	}
	if inv, err := snapshotInventory(store.Root); err != nil || len(inv) != 1 || inv[0].Name != "healthy" {
		t.Fatalf("active inventory: %v", err)
	}
}

func TestSnapshotQuarantineRejectsUnownedFiles(t *testing.T) {
	m, store, _ := snapshotFixture(t)
	saved, err := m.Snapshot(t.Context(), SnapshotOptions{Action: "save", Name: "broken"})
	if err != nil {
		t.Fatal(err)
	}
	dir := (snapshot.Store{Root: store.Root}).Saved(saved.ID)
	manifest := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(manifest, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	q := SnapshotOptions{Action: "quarantine", Name: saved.ID}
	target := filepath.Join(t.TempDir(), "external")
	if err := os.WriteFile(target, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"unknown", "symlink", "hardlink"} {
		path := filepath.Join(dir, "unknown")
		switch file {
		case "unknown":
			err = os.WriteFile(path, nil, 0600)
		case "symlink":
			path = filepath.Join(dir, "nodes", "meta", "other.qcow2")
			err = os.Symlink(target, path)
		case "hardlink":
			path = filepath.Join(dir, "nodes", "meta", "other.qcow2")
			err = os.Link(target, path)
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err = m.Snapshot(t.Context(), q); err == nil {
			t.Fatalf("quarantined %s", file)
		}
		if err = os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Snapshot(t.Context(), q); err != nil {
		t.Fatalf("corrupt manifest: %v", err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "keep" {
		t.Fatalf("external file changed: %v", err)
	}
}
