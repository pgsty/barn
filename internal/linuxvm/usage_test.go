package linuxvm

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/pgsty/barn/internal/spec"
)

func writeUsageImage(t *testing.T, path string, virtual int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	h := make([]byte, 32)
	copy(h, "QFI\xfb")
	binary.BigEndian.PutUint32(h[4:], 3)
	binary.BigEndian.PutUint64(h[24:], uint64(virtual))
	if err := os.WriteFile(path, h, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 16<<20); err != nil {
		t.Fatal(err)
	}
}

func TestDiskUsageReadsOnlyLinuxFilesAndCountsHardLinksOnce(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"images/u24/u24-base-arm64.qcow2":             "images",
		"nodes/db/root.qcow2":                         "roots",
		"nodes/db/log.qcow2":                          "data",
		"disks/gone/db/disk.qcow2":                    "retained",
		"snapshots/saved/foo/nodes/db/root.qcow2":     "snapshots",
		"snapshot-quarantine/bar/nodes/db/root.qcow2": "quarantine",
	}
	for file := range files {
		writeUsageImage(t, filepath.Join(root, file), 4*spec.GiB)
	}
	writeUsageImage(t, filepath.Join(root, "mac", "machines", "m", "data.qcow2"), 1*spec.GiB)
	outside := t.TempDir()
	writeUsageImage(t, filepath.Join(outside, "outside.qcow2"), 1*spec.GiB)
	if err := os.Symlink(outside, filepath.Join(root, "nodes", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "outside.qcow2"), filepath.Join(root, "nodes", "db", "link.qcow2")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "nodes", "db", "root.qcow2"), filepath.Join(root, "z-copy")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "events.jsonl"), []byte("log"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := InspectDiskUsage(t.Context(), root, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.Total.Files != len(files)+1 || got.Total.FileBytes != int64(len(files))*(16<<20)+3 || got.Total.VirtualBytes != int64(len(files))*4*spec.GiB || got.Total.AllocatedBytes <= 0 || got.Total.AllocatedBytes >= got.Total.FileBytes || len(got.Warnings) != 0 || len(got.Details) != got.Total.Files {
		t.Fatalf("disk usage: %+v", got)
	}
	for _, item := range got.Details {
		if item.Path != "events.jsonl" && files[item.Path] != item.Category {
			t.Fatalf("wrong category: %+v", item)
		}
	}
	var summed DiskBytes
	for _, c := range got.Categories {
		if err := summed.add(c.DiskBytes); err != nil {
			t.Fatal(err)
		}
	}
	if summed != got.Total {
		t.Fatalf("categories sum to %+v, want %+v", summed, got.Total)
	}
}

func TestDiskUsageRecognizesReattachedPersistentDisk(t *testing.T) {
	_, store, _ := snapshotFixture(t)
	node, err := store.ReadNode("meta")
	if err != nil {
		t.Fatal(err)
	}
	d := &node.DataDisks[0]
	d.Persistent = true
	d.Path = filepath.Join(store.Root, "disks", node.Node, d.Name, "disk.qcow2")
	writeUsageImage(t, d.Path, d.Size)
	if err := store.WriteNode(node); err != nil {
		t.Fatal(err)
	}
	check := func(root string) {
		t.Helper()
		got, err := InspectDiskUsage(t.Context(), root, true)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range got.Details {
			if filepath.Join(store.Root, item.Path) == d.Path {
				found = true
				if item.Category != "data" || item.VirtualBytes != d.Size {
					t.Fatalf("wrong classification: %+v", item)
				}
			}
		}
		if !found || len(got.Warnings) == 0 {
			t.Fatalf("missing attached disk or missing diagnostic for invalid fixture qcow2: %+v", got)
		}
	}
	check(store.Root)
	check(moveHomeBehindSymlink(t, store.Root))
}
