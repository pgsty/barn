package linuxvm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pgsty/barn/internal/disk"
	"github.com/pgsty/barn/internal/image"
	"github.com/pgsty/barn/internal/state"
)

func TestImageReferenceThroughMovedHome(t *testing.T) {
	fixture, _ := preparedStartFixture(t)
	root := fixture.Deployment.Root
	target := moveHomeBehindSymlink(t, root)
	relative := filepath.Join("images", "u24", "old.qcow2")
	check := CheckImageCacheInUse(target)
	err := check(t.Context(), image.Entry{Alias: "new"}, filepath.Join(target, relative), func(_ context.Context, path string) (disk.Info, error) {
		if !strings.HasPrefix(path, target+"/nodes/") {
			t.Fatalf("inspected old path %s", path)
		}
		return disk.Info{FullBackingFilename: filepath.Join(root, relative)}, nil
	})
	if err == nil || !strings.Contains(err.Error(), "still referenced") {
		t.Fatalf("missed the backing file under the old path: %v", err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	other, _ := preparedStartFixture(t)
	if err := os.Symlink(other.Deployment.Root, root); err != nil {
		t.Fatal(err)
	}
	err = check(t.Context(), image.Entry{Alias: "new"}, filepath.Join(target, relative), func(context.Context, string) (disk.Info, error) {
		t.Fatal("inspected another deployment's disk")
		return disk.Info{}, nil
	})
	if err == nil {
		t.Fatal("allowed replacing an image with uncertain references")
	}
}

func TestCheckImageCacheInUsePreservesReferencedBackingAfterCatalogDigestChange(t *testing.T) {
	t.Parallel()
	dataRoot := t.TempDir()
	entry := image.Entry{
		Alias:     "d13",
		Release:   "20261123.2671.1",
		Arch:      "arm64",
		CacheFile: "d13/d13-20261123.2671.1-arm64.qcow2",
		SHA256:    strings.Repeat("b", 64),
	}
	now := time.Now()
	node := state.NodeState{
		Schema: state.NodeSchema, BarnVersion: "test", Node: "meta", VMUUID: "instance",
		Phase: state.Running, Generation: 1, SpecHash: "fixture", CreatedAt: now, UpdatedAt: now,
		Image: state.Image{Alias: entry.Alias, Release: entry.Release, Digest: strings.Repeat("a", 64)},
	}
	if err := (state.Store{Root: dataRoot}).WriteNode(node); err != nil {
		t.Fatal(err)
	}
	check := CheckImageCacheInUse(dataRoot)
	err := check(context.Background(), entry, "/cache/d13.qcow2", func(context.Context, string) (disk.Info, error) {
		t.Fatal("inspect should not be called when alias/release already matches")
		return disk.Info{}, nil
	})
	if err == nil || !strings.Contains(err.Error(), "still referenced") {
		t.Fatalf("CheckImageCacheInUse = %v, want still referenced error", err)
	}
}
