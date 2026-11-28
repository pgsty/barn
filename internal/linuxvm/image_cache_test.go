package linuxvm

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/pgsty/barn/internal/disk"
	"github.com/pgsty/barn/internal/image"
	"github.com/pgsty/barn/internal/state"
)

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
