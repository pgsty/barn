package linuxvm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/persistent"
	"github.com/pgsty/barn/internal/state"
)

func TestDestroyAfterRemovingPersistentNodePreservesRetainedDisk(t *testing.T) {
	for _, unsafe := range []bool{false, true} {
		t.Run(map[bool]string{false: "owned", true: "unexpected artifact"}[unsafe], func(t *testing.T) {
			fixture, _ := preparedStartFixture(t)
			t.Setenv("BARN_HOME", fixture.Deployment.Root)
			store := state.Store{Root: fixture.Deployment.Root}
			_, meta := markFixtureDiskPersistent(t, store)
			writeDestroyKeyFixtures(t, fixture.Deployment.Root)
			if _, err := (Manager{BarnVersion: "test", Nodes: []string{meta.Node}}).DestroyNodes(context.Background()); err != nil {
				t.Fatal(err)
			}
			records, err := persistent.Inventory(fixture.Deployment.Root)
			if err != nil || len(records) != 1 {
				t.Fatalf("retained inventory: %+v %v", records, err)
			}
			before, err := os.Stat(records[0].Path)
			if err != nil {
				t.Fatal(err)
			}
			if unsafe {
				if err := os.WriteFile(filepath.Join(filepath.Dir(records[0].Path), "foreign-file"), []byte("unowned"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			manager := Manager{BarnVersion: "test"}
			_, err = manager.Destroy(context.Background())
			if unsafe && err == nil || !unsafe && err != nil {
				t.Fatalf("destroy with retained disk: %v", err)
			}
			after, err := os.Stat(records[0].Path)
			if err != nil || !os.SameFile(before, after) {
				t.Fatalf("destroy changed a retained disk: %v", err)
			}
			if unsafe {
				if _, err := store.ReadNode("node-1"); err != nil {
					t.Fatalf("unsafe inventory allowed peer deletion: %v", err)
				}
				return
			}
			if deleted, err := manager.DeletePersistent(context.Background()); err != nil || len(deleted) != 1 {
				t.Fatalf("explicit persistent deletion: %+v %v", deleted, err)
			}
		})
	}
}

func TestPurgeResidualRefusesWhenDeploymentStateAppearsUnderLock(t *testing.T) {
	root := filepath.Join(t.TempDir(), "barn-home")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(root, "state.json")
	if err := os.WriteFile(statePath, []byte(`{"schema":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BARN_HOME", root)
	_, err := (Manager{BarnVersion: "test"}).PurgeResidual(context.Background())
	class, _, _ := failure.Classify(err)
	if err == nil || class != failure.Conflict || !strings.Contains(err.Error(), "deployment state appeared") {
		t.Fatalf("PurgeResidual with state.json = %v (class=%s), want conflict", err, class)
	}
	if _, statErr := os.Stat(statePath); statErr != nil {
		t.Fatalf("PurgeResidual removed concurrent state.json: %v", statErr)
	}
}

func TestDeploymentInUseFailsClosedOnBadRootOrUnreadableNode(t *testing.T) {
	t.Setenv("BARN_HOME", "/")
	if err := DeploymentInUse(context.Background()); err == nil {
		t.Fatal("DeploymentInUse succeeded on unsafe BARN_HOME=/")
	}

	root := filepath.Join(t.TempDir(), "fresh")
	t.Setenv("BARN_HOME", root)
	if err := DeploymentInUse(context.Background()); err != nil {
		t.Fatalf("DeploymentInUse failed on absent deployment: %v", err)
	}

	nodeDir := filepath.Join(root, "nodes", "meta")
	if err := os.MkdirAll(nodeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "node.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := DeploymentInUse(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot read node meta state") {
		t.Fatalf("DeploymentInUse did not fail closed on unreadable node state: %v", err)
	}
}
