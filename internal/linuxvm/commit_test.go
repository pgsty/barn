package linuxvm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/state"
)

func commitFixture(t *testing.T, disks diskOps) (deploymentInfo, prepareOptions, []prepareOutcome) {
	t.Helper()
	root := t.TempDir()
	deploymentValue := deploymentInfo{Root: root}
	config := privatePrepareConfig(t, deploymentValue.Root, disks)
	// privatePrepareConfig creates a fresh intent; rebuild it for the current
	// owner before preparing or committing state.
	var err error
	config.Plan, err = buildPlanForRoot(fsutil.CanonicalOrClean(root), config.Resolved, os.Getuid(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	publicKey, privateKey := testSSHKeyPair(t)
	config.Seeds, err = renderSeeds(config.Resolved, config.Plan, seedData{
		PublicKey:  publicKey,
		PrivateKey: privateKey,
		SpecHashes: config.NodeHashes, Generation: map[string]uint64{"meta": 1, "node-1": 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	outcomes := prepareAll(context.Background(), config, 2)
	return deploymentValue, config, outcomes
}

func TestPrepareJournalAfterMovingHome(t *testing.T) {
	deployment, config, outcomes := commitFixture(t, &fakePrivateDisks{})
	if _, err := commitPrepared(deployment, config, outcomes[:1], "test"); err != nil {
		t.Fatal(err)
	}
	deployment.Root = moveHomeBehindSymlink(t, deployment.Root)
	if err := finalizePrepared(deployment, outcomes[0].Node); err != nil {
		t.Fatal(err)
	}
	if _, err := rollbackPrepared(deployment, outcomes[1].Node, true); err != nil {
		t.Fatal(err)
	}
	for i, outcome := range outcomes {
		if _, err := os.Lstat(outcome.Artifacts.Journal); !os.IsNotExist(err) {
			t.Fatalf("journal for %s remains: %v", outcome.Node, err)
		}
		if _, err := os.Stat(outcome.Artifacts.Root); (i == 0 && err != nil) || (i == 1 && !os.IsNotExist(err)) {
			t.Fatalf("wrong disk outcome for %s: %v", outcome.Node, err)
		}
	}
}

func TestCommitPreparedStateAndFinalization(t *testing.T) {
	deploymentValue, config, outcomes := commitFixture(t, &fakePrivateDisks{})
	result, err := commitPrepared(deploymentValue, config, outcomes, "test-version")
	if err != nil || len(result.Nodes) != 2 || len(result.Failed) != 0 || result.Deployment.Resolved.Network != "private" {
		t.Fatalf("commit result = %#v, %v", result, err)
	}
	store := state.Store{Root: deploymentValue.Root}
	for _, node := range result.Nodes {
		persisted, err := store.ReadNode(node.Node)
		if err != nil || persisted.Phase != state.Prepared || persisted.VMUUID != node.VMUUID {
			t.Fatalf("persisted node %s = %#v, %v", node.Node, persisted, err)
		}
		journalPath := filepath.Join(filepath.Dir(node.RootDisk), "private-prepare.json")
		journal, err := readPrepareJournal(journalPath)
		if err != nil || !journal.StateCommitted {
			t.Fatalf("committed journal %s = %#v, %v", node.Node, journal, err)
		}
	}
	// State commit is idempotent before the finalizer removes the journal.
	second, err := commitPrepared(deploymentValue, config, outcomes, "test-version")
	if err != nil || len(second.Nodes) != 2 {
		t.Fatalf("idempotent commit = %#v, %v", second, err)
	}
	for _, node := range result.Nodes {
		if err := finalizePrepared(deploymentValue, node.Node); err != nil {
			t.Fatal(err)
		}
		if err := finalizePrepared(deploymentValue, node.Node); err != nil {
			t.Fatalf("repeated finalization: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(filepath.Dir(node.RootDisk), "private-prepare.json")); !os.IsNotExist(err) {
			t.Fatalf("finalized journal remains for %s: %v", node.Node, err)
		}
	}
}

func TestCommitPreparedPreservesSuccessfulNodeOnPeerFailure(t *testing.T) {
	deploymentValue, config, outcomes := commitFixture(t, &fakePrivateDisks{failSubstring: "node-1/root.qcow2"})
	result, err := commitPrepared(deploymentValue, config, outcomes, "test-version")
	if err != nil || len(result.Nodes) != 1 || len(result.Failed) != 1 || result.Nodes[0].Node != "meta" || result.Failed[0] != "node-1" {
		t.Fatalf("partial commit = %#v, %v", result, err)
	}
	store := state.Store{Root: deploymentValue.Root}
	if _, err := store.ReadNode("meta"); err != nil {
		t.Fatalf("successful peer state missing: %v", err)
	}
	if _, err := store.ReadNode("node-1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed peer gained state: %v", err)
	}
	partial, err := readPrepareJournal(filepath.Join(deploymentValue.Root, "nodes", "node-1", "private-prepare.json"))
	if err != nil || partial.Prepared || partial.StateCommitted {
		t.Fatalf("failed peer journal = %#v, %v", partial, err)
	}
}

func TestRecoverNodeCommitBeforeJournalRewrite(t *testing.T) {
	d, c, o := commitFixture(t, &fakePrivateDisks{})
	store := state.Store{Root: d.Root}
	if err := store.WriteDeployment(desiredDeploymentState(c.Resolved, c.SpecHash, "test", time.Now())); err != nil {
		t.Fatal(err)
	}
	a := *o[0].Artifacts
	j, err := readPrepareJournal(a.Journal)
	if err != nil {
		t.Fatal(err)
	}
	n, err := stateForArtifacts(c, d, a, j, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteNode(n); err != nil {
		t.Fatal(err)
	}
	if _, err := rollbackPrepared(d, n.Node, true); err == nil {
		t.Fatal("rolled back durable node")
	}
	// Even with a durable state file, ambiguous ownership must preserve both files.
	changed := n
	changed.RootDisk = filepath.Join(filepath.Dir(n.RootDisk), "other.qcow2")
	if err := store.WriteNode(changed); err != nil {
		t.Fatal(err)
	}
	if err := finalizePrepared(d, n.Node); err == nil {
		t.Fatal("accepted mismatched committed artifacts")
	}
	if _, err := os.Stat(a.Journal); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteNode(n); err != nil {
		t.Fatal(err)
	}
	m := Manager{DataRoot: d.Root, BarnVersion: "test", Nodes: []string{n.Node}}
	desired := cloneResolved(c.Resolved)
	desired.Nodes[0].CPUs++
	if _, err := m.Resize(context.Background(), desired); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.Journal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal: %v", err)
	}
	if _, err := os.Stat(n.RootDisk); err != nil {
		t.Fatal(err)
	}
	if err := finalizePrepared(d, n.Node); err != nil {
		t.Fatal(err)
	}
}
