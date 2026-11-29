package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/disk"
	"github.com/pgsty/barn/internal/execx"
)

type pruneRunner struct{ virtualSize int64 }

func (runner pruneRunner) Run(_ context.Context, _ string, args ...string) (execx.Result, error) {
	if len(args) == 0 || args[0] != "info" {
		return execx.Result{}, fmt.Errorf("unexpected qemu-img args: %v", args)
	}
	data, _ := json.Marshal(disk.Info{Filename: args[len(args)-1], Format: "qcow2", VirtualSize: runner.virtualSize})
	return execx.Result{Stdout: data}, nil
}

func writeCachedFixture(t *testing.T, store Store, family, filename, content string) (Entry, string) {
	t.Helper()
	hash := sha256.Sum256([]byte(content))
	digest := hex.EncodeToString(hash[:])
	entry := Entry{Alias: family, CacheFile: family + "/" + filename, SHA256: digest, Format: "qcow2", ArtifactSize: int64(len(content)), VirtualSize: 1 << 30}
	imagePath, err := store.Path(entry)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(imagePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imagePath, []byte(content), 0o444); err != nil {
		t.Fatal(err)
	}
	return entry, imagePath
}

func TestPruneDryRunAndApplyReadableImages(t *testing.T) {
	t.Parallel()
	dataRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataRoot, "locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	store := Store{
		DataRoot:          dataRoot,
		QEMUImg:           "/fake/qemu-img",
		Runner:            pruneRunner{virtualSize: 1 << 30},
		ReferenceLockPath: filepath.Join(dataRoot, "locks", "allocator.lock"),
	}
	events := make(map[string]activity.Event)
	store.Progress = func(event activity.Event) {
		if event.Item != "" {
			events[event.Item] = event
		}
	}
	keep, keepPath := writeCachedFixture(t, store, "u24", "u24-1-arm64.qcow2", "keep-image")
	remove, removePath := writeCachedFixture(t, store, "u22", "u22-1-arm64.qcow2", "remove-image")
	resolver := func() ([]Entry, error) { return []Entry{keep}, nil }

	dryRun, err := store.Prune(context.Background(), false, resolver)
	if err != nil || len(dryRun.Items) != 1 || dryRun.Items[0].Digest != remove.SHA256 || dryRun.Items[0].Applied {
		t.Fatalf("dry-run prune = %#v, %v", dryRun, err)
	}
	if events[remove.CacheFile].State != "planned" || !events[remove.CacheFile].Done || events[keep.CacheFile].State != "kept" {
		t.Fatalf("prune preview misrepresented changes: %+v", events)
	}
	for _, pathname := range []string{keepPath, removePath} {
		if _, err := os.Lstat(pathname); err != nil {
			t.Fatalf("dry run removed %s: %v", pathname, err)
		}
	}

	applied, err := store.Prune(context.Background(), true, resolver)
	if err != nil || len(applied.Items) != 1 || !applied.Items[0].Applied {
		t.Fatalf("applied prune = %#v, %v", applied, err)
	}
	if events[remove.CacheFile].State != "removed" || events[keep.CacheFile].State != "kept" {
		t.Fatalf("prune result lost removed or retained image: %+v", events)
	}
	if _, err := os.Lstat(removePath); !os.IsNotExist(err) {
		t.Fatalf("pruned path remains: %s: %v", removePath, err)
	}
	if _, err := os.Lstat(keepPath); err != nil {
		t.Fatalf("referenced image removed: %v", err)
	}

	// A damaged backing file still has the filename stored in the VM's
	// overlay, even when its bytes no longer match the recorded digest.
	keep.SHA256 = strings.Repeat("a", 64)
	for _, apply := range []bool{false, true} {
		if _, err := store.Prune(t.Context(), apply, resolver); !errors.Is(err, ErrIntegrity) {
			t.Fatalf("damaged referenced base, apply=%t: %v", apply, err)
		}
		if _, err := os.Stat(keepPath); err != nil {
			t.Fatalf("lost referenced base: %v", err)
		}
	}
}

func TestPruneDryRunAndApplyOrphanedStagingFiles(t *testing.T) {
	t.Parallel()
	dataRoot := t.TempDir()
	family := filepath.Join(dataRoot, "images", "u24")
	for _, directory := range []string{family, filepath.Join(dataRoot, "locks")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	staging := filepath.Join(family, ".download-orphan.partial")
	unmanaged := filepath.Join(family, ".notes.partial")
	for _, pathname := range []string{staging, unmanaged} {
		if err := os.WriteFile(pathname, []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store := Store{
		DataRoot:          dataRoot,
		QEMUImg:           "/fake/qemu-img",
		Runner:            pruneRunner{virtualSize: 1 << 30},
		ReferenceLockPath: filepath.Join(dataRoot, "locks", "allocator.lock"),
	}
	resolver := func() ([]Entry, error) { return nil, nil }
	dryRun, err := store.Prune(context.Background(), false, resolver)
	if err != nil || len(dryRun.Items) != 1 || dryRun.Items[0].Kind != "staging" || dryRun.Items[0].ImagePath != staging || dryRun.Items[0].Digest != "" || dryRun.Items[0].Applied {
		t.Fatalf("staging dry-run prune = %#v, %v", dryRun, err)
	}
	if _, err := os.Lstat(staging); err != nil {
		t.Fatalf("dry run removed staging file: %v", err)
	}
	applied, err := store.Prune(context.Background(), true, resolver)
	if err != nil || len(applied.Items) != 1 || applied.Items[0].Kind != "staging" || !applied.Items[0].Applied {
		t.Fatalf("staging apply prune = %#v, %v", applied, err)
	}
	if _, err := os.Lstat(staging); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging file remains: %v", err)
	}
	if _, err := os.Lstat(unmanaged); err != nil {
		t.Fatalf("unmanaged partial file was removed: %v", err)
	}
}

func TestPrunePreviewLeavesExistingDirectoriesUntouched(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	service := Service{DataRoot: root, Repository: t.TempDir(), QEMUImg: "/fake/qemu-img", Runner: pruneRunner{virtualSize: 1 << 30}}
	for _, directory := range []string{root, filepath.Join(root, "images")} {
		if err := os.MkdirAll(directory, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(directory, 0o750); err != nil {
			t.Fatal(err)
		}
		if _, err := service.PruneAll(t.Context(), false, nil); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(directory)
		if err != nil || info.Mode().Perm() != 0o750 {
			t.Fatalf("preview changed directory permissions: %s, %v", directory, err)
		}
		files, err := os.ReadDir(directory)
		if err != nil || len(files) != 0 {
			t.Fatalf("preview created files in %s: %v, %v", directory, files, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "locks")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preview created locks directory: %v", err)
	}
}

func TestPruneDryRunAndApplyQuarantinedImages(t *testing.T) {
	t.Parallel()
	dataRoot := t.TempDir()
	family := filepath.Join(dataRoot, "images", "u24")
	for _, directory := range []string{family, filepath.Join(dataRoot, "locks")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	quarantined := filepath.Join(family, "u24-1-arm64.qcow2.corrupt-123456789")
	if err := os.WriteFile(quarantined, []byte("damaged image"), 0o444); err != nil {
		t.Fatal(err)
	}
	store := Store{
		DataRoot:          dataRoot,
		QEMUImg:           "/fake/qemu-img",
		Runner:            pruneRunner{virtualSize: 1 << 30},
		ReferenceLockPath: filepath.Join(dataRoot, "locks", "allocator.lock"),
	}
	resolver := func() ([]Entry, error) { return nil, nil }
	dryRun, err := store.Prune(context.Background(), false, resolver)
	if err != nil || len(dryRun.Items) != 1 || dryRun.Items[0].Kind != "quarantine" || dryRun.Items[0].Digest != "" || dryRun.Items[0].Applied {
		t.Fatalf("quarantine dry-run prune = %#v, %v", dryRun, err)
	}
	applied, err := store.Prune(context.Background(), true, resolver)
	if err != nil || len(applied.Items) != 1 || applied.Items[0].Kind != "quarantine" || !applied.Items[0].Applied {
		t.Fatalf("quarantine apply prune = %#v, %v", applied, err)
	}
	if _, err := os.Lstat(quarantined); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("quarantined image remains: %v", err)
	}
}

func TestPruneProtectsActiveExplicitRepositoryCatalog(t *testing.T) {
	t.Parallel()
	dataRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataRoot, "locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	store := Store{
		DataRoot:          dataRoot,
		QEMUImg:           "/fake/qemu-img",
		Runner:            pruneRunner{virtualSize: 1 << 30},
		ReferenceLockPath: filepath.Join(dataRoot, "locks", "allocator.lock"),
	}
	keep, _ := writeCachedFixture(t, store, "d13", "d13-1-arm64.qcow2", "keep-custom-repo")
	remove, _ := writeCachedFixture(t, store, "u22", "u22-1-arm64.qcow2", "remove-custom-repo")
	repository := t.TempDir()
	catalog := EmbeddedCatalog()
	catalog.Version = 1
	imageRecord := catalog.Images["d13"]
	version := imageRecord.Versions[imageRecord.Channels["stable"]]
	artifact := version.Variants["arm64"]
	artifact.File = "images/d13-1-arm64.qcow2"
	artifact.SHA256 = keep.SHA256
	artifact.ArtifactSize = int64(len("keep-custom-repo"))
	artifact.VirtualSize = 1 << 30
	version.Variants["arm64"] = artifact
	imageRecord.Versions[imageRecord.Channels["stable"]] = version
	catalog.Images["d13"] = imageRecord
	data, err := json.Marshal(catalog)
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(repository, CatalogFilename)
	if err := os.WriteFile(source, data, 0o600); err != nil {
		t.Fatal(err)
	}
	manager := ManifestManager{DataRoot: dataRoot, Repository: repository, AllowUnsigned: true}
	if _, err := manager.Sync(context.Background(), source, false); err != nil {
		t.Fatal(err)
	}
	service := Service{DataRoot: dataRoot, Repository: repository, QEMUImg: "/fake/qemu-img", Runner: pruneRunner{virtualSize: 1 << 30}}
	report, err := service.PruneAll(context.Background(), false, nil)
	if err != nil || len(report.Items) != 1 || report.Items[0].Digest != remove.SHA256 || strings.Contains(report.Items[0].ImagePath, "d13-1") {
		t.Fatalf("custom repository prune = %#v, %v", report, err)
	}
}

func TestPruneApplyFailsClosedWithoutReferenceLockPath(t *testing.T) {
	t.Parallel()
	dataRoot := t.TempDir()
	store := Store{DataRoot: dataRoot, QEMUImg: "/fake/qemu-img", Runner: pruneRunner{virtualSize: 1 << 30}}
	_, removePath := writeCachedFixture(t, store, "u22", "u22-1-arm64.qcow2", "remove-image")
	resolver := func() ([]Entry, error) { return nil, nil }
	if _, err := store.Prune(context.Background(), false, resolver); err != nil {
		t.Fatalf("dry-run prune unexpectedly required reference lock: %v", err)
	}
	if _, err := store.Prune(context.Background(), true, resolver); err == nil || !strings.Contains(err.Error(), "reference lock path") {
		t.Fatalf("apply prune succeeded without reference lock path: %v", err)
	}
	if _, err := os.Stat(removePath); err != nil {
		t.Fatalf("fail-closed prune removed file: %v", err)
	}
	service := Service{
		DataRoot:          dataRoot,
		Repository:        t.TempDir(),
		QEMUImg:           "/fake/qemu-img",
		Runner:            pruneRunner{virtualSize: 1 << 30},
		ReferenceLockPath: filepath.Join(dataRoot, "locks", "allocator.lock"),
	}
	if _, err := service.PruneAll(context.Background(), true, nil); err == nil || !strings.Contains(err.Error(), "node reference resolver") {
		t.Fatalf("Service.PruneAll(apply=true, nil) unexpectedly succeeded: %v", err)
	}
}
