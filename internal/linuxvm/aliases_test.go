package linuxvm

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pgsty/barn/internal/image"
	"github.com/pgsty/barn/internal/state"
)

func TestAliasChangesKeepNodeAndSnapshotIdentities(t *testing.T) {
	fixture, original, nodes := retiredImageFixture(t, true)
	store := state.Store{Root: fixture.Deployment.Root}
	m := deploymentTestManager(t, fixture)
	m.Nodes = nil
	writeRecoveryKeys(t, store.Root)
	for i, node := range nodes {
		stored, err := store.ReadNode(node.Node)
		if err != nil {
			t.Fatal(err)
		}
		nodes[i] = stored
	}
	m.lookupImageFn = func(_ context.Context, _, _ string) (image.Entry, error) {
		t.Fatal("alias update looked up a retired image")
		return image.Entry{}, nil
	}
	initial := deploymentStateFor(t, original)
	current := initial
	for _, aliases := range [][2][]string{
		{{"db.example", "a.example"}, {"admin.example"}},
		{{"admin.example"}, {"a.example", "db.example"}},
		{nil, nil},
		{original.Nodes[0].Aliases, original.Nodes[1].Aliases},
	} {
		desired := cloneResolved(original)
		for i := range desired.Nodes {
			desired.Nodes[i].Aliases = aliases[i]
		}
		plan, err := m.Plan(t.Context(), desired)
		if err != nil || plan.Action != "converge" || plan.Destructive || len(plan.Aliases) == 0 || len(plan.Recreate)+len(plan.Resize) != 0 {
			t.Fatalf("plan = %+v, %v", plan, err)
		}
		if before, err := store.ReadDeployment(); err != nil || before.SpecHash != current.SpecHash {
			t.Fatalf("plan modified state: %v", err)
		}
		next := preserveCommittedDefinitions(store, current.Resolved, desired)
		if err := ensureDeploymentState(store, deploymentStateFor(t, next)); err != nil {
			t.Fatal(err)
		}
		previous := current
		current, err = store.ReadDeployment()
		if err != nil || current.SpecHash != plan.SpecHash || current.SpecHash == previous.SpecHash {
			t.Fatalf("deployment hash = %s, plan = %s, %v", current.SpecHash, plan.SpecHash, err)
		}
		if err := checkUpState(store, previous.SpecHash); err == nil {
			t.Fatal("stale preflight accepted")
		}
		ssh, err := m.SSHConfig(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		entries, err := m.HostEntries(t.Context())
		if err != nil || len(entries) != len(nodes) {
			t.Fatalf("hosts = %+v, %v", entries, err)
		}
		for i, node := range nodes {
			got, err := store.ReadNode(node.Node)
			if err != nil || !reflect.DeepEqual(got, node) {
				t.Fatalf("node %s changed: %v", node.Node, err)
			}
			before, err := snapshotSpecHash(original, node.Node)
			if err != nil {
				t.Fatal(err)
			}
			if after, err := snapshotSpecHash(current.Resolved, node.Node); err != nil || after != before {
				t.Fatalf("snapshot identity changed for %s: %v", node.Node, err)
			}
			want := append([]string{node.Node, entries[i].Address}, aliases[i]...)
			if !slices.Equal(entries[i].Names[1:], aliases[i]) || !strings.Contains(ssh, "Host "+strings.Join(want, " ")+"\n") {
				t.Fatalf("alias publication = %+v, %s", entries, ssh)
			}
			slices.Reverse(desired.Nodes[i].Aliases)
		}
		retry, err := m.Plan(t.Context(), desired)
		if err != nil || retry.SpecHash != current.SpecHash || len(retry.Aliases) != 0 || len(retry.Changes) != 0 {
			t.Fatalf("alias order or retry caused drift: %+v %v", retry, err)
		}
	}
	if initial.SpecHash != current.SpecHash {
		t.Fatal("reverting aliases failed to restore the legacy state representation")
	}
}

func TestAliasUpdatesRespectResourceAndRecreateBoundaries(t *testing.T) {
	fixture, original, nodes := retiredImageFixture(t, false)
	m := deploymentTestManager(t, fixture)
	store := state.Store{Root: fixture.Deployment.Root}
	defer assertCatalogOperationsPreserveFiles(t, fixture, nodes)()
	desired := cloneResolved(original)
	desired.Nodes[0].Aliases = []string{"db.example"}
	desired.Nodes[0].CPUs++
	plan, err := m.Plan(t.Context(), desired)
	if err != nil || plan.Action != "resize" || !slices.Equal(plan.Resize, m.Nodes) || !slices.Equal(plan.Aliases, m.Nodes) || plan.Destructive {
		t.Fatalf("plan = %+v %v", plan, err)
	}
	if _, err := m.Up(t.Context(), desired); !errors.Is(err, ErrResizeRequired) {
		t.Fatalf("expected resize before alias edit: %v", err)
	}
	target, resize, err := resizeTargets(original, desired, m.Nodes, store)
	if err != nil || !slices.Equal(resize, m.Nodes) || !slices.Equal(target.Nodes[0].Aliases, original.Nodes[0].Aliases) {
		t.Fatalf("resource change leaked aliases: %+v %v", target, err)
	}
	after := preserveCommittedDefinitions(store, target, desired)
	if got := deploymentStateFor(t, after).SpecHash; got != plan.SpecHash {
		t.Fatalf("resize then up hash %s, planned %s", got, plan.SpecHash)
	}
	desired.Nodes[0].Address = "10.10.10.77"
	if _, err := m.Up(t.Context(), desired); !errors.Is(err, ErrRecreateRequired) {
		t.Fatalf("address drift accepted: %v", err)
	}
	for _, alias := range []string{"node-1", "bad name", "UPPER"} {
		desired.Nodes[0].Aliases = []string{alias}
		if err := validateResolved(desired); err == nil {
			t.Fatalf("accepted invalid alias %q", alias)
		}
	}
}

func TestAliasCommitRequiresOriginalIdentity(t *testing.T) {
	fixture, original, nodes := retiredImageFixture(t, false)
	store := state.Store{Root: fixture.Deployment.Root}
	defer assertCatalogOperationsPreserveFiles(t, fixture, nodes)()
	for _, change := range []string{"missing history", "forged history", "different address"} {
		desired := cloneResolved(original)
		node := withAliases(desired.Nodes[0], []string{"db.example"})
		switch change {
		case "missing history":
			node.IdentityAliases = nil
		case "forged history":
			node.IdentityAliases = []string{"other.example"}
		case "different address":
			node.Address = "10.10.10.77"
		}
		desired.Nodes[0] = node
		if err := ensureDeploymentState(store, deploymentStateFor(t, desired)); err == nil {
			t.Fatalf("accepted %s during an alias edit", change)
		}
	}
}
