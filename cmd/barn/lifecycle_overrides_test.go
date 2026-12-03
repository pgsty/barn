package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pgsty/barn/internal/config"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/image"
	"github.com/pgsty/barn/internal/linuxvm"
	"github.com/pgsty/barn/internal/platform"
	"github.com/pgsty/barn/internal/qemu"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
)

const overrideInventory = `all:
  vars: { vm_image: el9, vm_version: 9, vm_arch: arm64 }
  children:
    nodes:
      hosts:
        10.10.10.10: { nodename: meta }
        10.10.10.11: { nodename: node1, vm_image: d13, vm_version: 13 }
`

func TestLifecycleOverridesReplaceInheritedAndNodeImagesWithoutMutatingSource(t *testing.T) {
	t.Parallel()
	file, err := config.ParseInventory([]byte(overrideInventory))
	if err != nil {
		t.Fatal(err)
	}
	original, err := file.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	originalHash, _ := spec.Hash(original)
	input, err := (vmInputs{Image: "ubuntu24:stable", Arch: "x64"}).resolve(false, true)
	options := lifecycleOptions{vmInputs: input}
	if err != nil || options.Image != "u24:stable" || options.Arch != "amd64" {
		t.Fatalf("normalized options: %+v, %v", options, err)
	}
	for _, selected := range [][]string{nil, {"meta"}} {
		resolved := applyLifecycleOverrides(original, selected, options)
		if resolved.Arch != "amd64" || resolved.Image != original.Image || resolved.Nodes[0].Image != "u24:stable" {
			t.Fatalf("wrong override: %+v", resolved)
		}
		if selected == nil && resolved.Nodes[1].Image != "u24:stable" || selected != nil && resolved.Nodes[1].Image != original.Nodes[1].Image {
			t.Fatalf("wrong selected image scope: %+v", resolved.Nodes)
		}
		if repeated := applyLifecycleOverrides(resolved, selected, options); !reflect.DeepEqual(repeated, resolved) {
			t.Fatal("host-setup retry changed override semantics")
		}
	}
	if got, _ := spec.Hash(original); got != originalHash {
		t.Fatal("override mutated the source specification")
	}
	native := applyLifecycleOverrides(original, nil, lifecycleOptions{vmInputs: vmInputs{Arch: "native"}})
	if native.Arch != "" {
		t.Fatalf("native did not reset inventory architecture: %q", native.Arch)
	}
	// Writing the equivalent vm_* values must not introduce a second round of
	// drift caused by a different default-image envelope or redundant images.
	persistedText := strings.ReplaceAll(overrideInventory, "vm_image: el9, vm_version: 9, vm_arch: arm64", "vm_image: u24, vm_arch: amd64")
	persistedText = strings.ReplaceAll(persistedText, ", vm_image: d13, vm_version: 13", "")
	persistedFile, err := config.ParseInventory([]byte(persistedText))
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := persistedFile.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	overridden := applyLifecycleOverrides(original, nil, lifecycleOptions{vmInputs: vmInputs{Image: "u24", Arch: "amd64"}})
	if !reflect.DeepEqual(persisted, overridden) {
		t.Fatalf("saved config and override differ:\nsaved=%+v\noverride=%+v", persisted, overridden)
	}
}

func TestPlanUsesImageAndArchOverridesWithoutWritingInventory(t *testing.T) {
	t.Setenv("BARN_HOME", filepath.Join(t.TempDir(), "barn"))
	t.Setenv("BARN_REPO", "")
	path := filepath.Join(t.TempDir(), "inventory.yml")
	if err := os.WriteFile(path, []byte(overrideInventory), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"plan", "-f", path, "-I", "u24", "-A", "x86_64", "--json"}, &out, &errOut); code != exitOK {
		t.Fatalf("plan failed: %d %s %s", code, &out, &errOut)
	}
	var plan linuxvm.LifecyclePlan
	if err := json.Unmarshal(out.Bytes(), &plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Images) != 1 || !strings.HasPrefix(plan.Images[0], "u24@") || !strings.HasSuffix(plan.Images[0], "/amd64") || len(plan.Create) != 2 {
		t.Fatalf("plan ignored image/arch override: %+v", plan)
	}
	if content, err := os.ReadFile(path); err != nil || string(content) != overrideInventory {
		t.Fatalf("inventory changed: %q, %v", content, err)
	}
	for _, want := range []string{"vm_image", "vm_version", "vm_arch"} {
		if !strings.Contains(errOut.String(), want) {
			t.Fatalf("missing persistence hint %q: %s", want, &errOut)
		}
	}
}

func TestUpRejectsInvalidOverridesBeforePreparingHost(t *testing.T) {
	root := filepath.Join(t.TempDir(), "barn")
	t.Setenv("BARN_HOME", root)
	for _, args := range [][]string{
		{"-I", "el9/name"}, {"--image="}, {"-I", " "},
		{"-A", "s390x"}, {"--arch="}, {"-A", " "},
	} {
		var out, errOut bytes.Buffer
		if code := run(append([]string{"up"}, args...), &out, &errOut); code != exitUsage {
			t.Fatalf("up %v: %d %s %s", args, code, &out, &errOut)
		}
		if !strings.Contains(errOut.String(), "--image") && !strings.Contains(errOut.String(), "--arch") {
			t.Fatalf("missing flag error for %v: %s", args, &errOut)
		}
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("invalid overrides created state: %v", err)
	}
}

func TestScopedPlanFollowUpPreservesSelectorsAndOverrides(t *testing.T) {
	t.Setenv("BARN_HOME", filepath.Join(t.TempDir(), "barn"))
	t.Setenv("BARN_REPO", "")
	path := filepath.Join(t.TempDir(), "inventory.yml")
	if err := os.WriteFile(path, []byte(overrideInventory), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"plan", "-f", path, "-I", "u24", "-A", "x86_64", "node1"}, &out, &errOut); code != exitOK {
		t.Fatalf("plan failed: %d %s %s", code, &out, &errOut)
	}
	want := "barn up -f " + fsutil.ShellQuote(path) + " --image u24 --arch amd64 node1"
	if !strings.Contains(out.String(), "apply: "+want+")") {
		t.Fatalf("scoped plan expanded its follow-up scope; want %q in:\n%s", want, &out)
	}
}

func TestPlanFollowUpPreservesExplicitDefaultRepository(t *testing.T) {
	t.Setenv("BARN_HOME", filepath.Join(t.TempDir(), "barn"))
	t.Setenv("BARN_REPO", image.MirrorRepositoryURL)
	path := filepath.Join(t.TempDir(), "inventory.yml")
	if err := os.WriteFile(path, []byte(overrideInventory), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"plan", "-f", path, "-I", "u24", "--repo", image.DefaultRepositoryURL, "meta"}, &out, &errOut); code != exitOK {
		t.Fatalf("plan failed: %d %s %s", code, &out, &errOut)
	}
	want := "barn up -f " + fsutil.ShellQuote(path) + " --image u24 --repo " + image.DefaultRepositoryURL + " meta"
	if !strings.Contains(out.String(), "apply: "+want+")") {
		t.Fatalf("explicit repository was lost; want %q in:\n%s", want, &out)
	}
}

func TestPlanArchitectureChangeIncludesUncreatedNodesInFollowUpScope(t *testing.T) {
	root := t.TempDir()
	t.Setenv("BARN_HOME", root)
	t.Setenv("BARN_REPO", "")
	inventory := strings.NewReplacer(", vm_version: 13", "", ", vm_version: 9", "").Replace(overrideInventory)
	file, err := config.ParseInventory([]byte(inventory))
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := file.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	hash, err := spec.Hash(resolved)
	if err != nil {
		t.Fatal(err)
	}
	store := state.Store{Root: root}
	now := time.Now().UTC()
	if err := store.WriteDeployment(state.DeploymentState{Schema: state.DeploymentSchema, BarnVersion: "test", SpecHash: hash, Resolved: resolved, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	nodeHash, err := spec.NodeHash(resolved, "meta")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteNode(state.NodeState{
		Schema: state.NodeSchema, BarnVersion: "test", Node: "meta",
		VMUUID: "018f4b8e-1234-4abc-9def-0123456789ab", Phase: state.Stopped,
		Generation: 1, SpecHash: nodeHash, CreatedAt: now, UpdatedAt: now,
		Invocation: qemu.Invocation{Binary: "/fixture/qemu-system-aarch64", Args: []string{"-accel", "hvf"}},
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "barn.yml")
	if err := os.WriteFile(path, []byte(inventory), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, selected := range [][]string{nil, {"meta", "node1"}, {"meta"}} {
		var out, errOut bytes.Buffer
		args := append([]string{"plan", "-f", path, "-A", "amd64"}, selected...)
		if code := run(args, &out, &errOut); code != exitOK {
			t.Fatalf("plan %v failed: %d %s %s", selected, code, &out, &errOut)
		}
		if len(selected) == 1 {
			if !strings.Contains(out.String(), "blocked") || strings.Contains(out.String(), "apply:") {
				t.Fatalf("blocked plan offered an invalid command:\n%s", &out)
			}
			continue
		}
		want := lifecycleNodeCommand("recreate", path, selected, lifecycleRetryOptions{vmInputs: vmInputs{Arch: "amd64"}})
		if strings.Count(out.String(), "apply:") != 1 || !strings.Contains(out.String(), "apply: "+want+")") {
			t.Fatalf("expected one applicable recreation command %q:\n%s", want, &out)
		}
		desired := resolved
		desired.Arch = "amd64"
		if _, err := (linuxvm.Manager{Nodes: selected}).RecreateTargets(desired); err != nil {
			t.Fatalf("suggested recreation scope %v is not applicable: %v", selected, err)
		}
	}
}

func TestPlanKeepsAnExistingLabsImageDefault(t *testing.T) {
	root := isolatedVMInputs(t)
	t.Chdir(t.TempDir())
	const inventory = `all:
  hosts:
    10.10.10.10: {nodename: meta}
    10.10.10.11: {nodename: ubuntu, vm_image: u24}
    10.10.10.12: {nodename: debian, vm_image: d13}
    10.10.10.13: {nodename: pinned, vm_image: u24@20261017.0.1}
    10.10.10.14: {nodename: versioned, vm_version: 20261017}
`
	file, err := config.ParseInventory([]byte(inventory), config.InventoryOptions{DefaultImage: "u24"})
	if err != nil {
		t.Fatal(err)
	}
	applied, err := file.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if applied.Image != "u24" || applied.Nodes[0].Image != "" || applied.Nodes[1].Image != "" ||
		applied.Nodes[2].Image != "d13" || applied.Nodes[3].Image != "u24@20261017.0.1" || applied.Nodes[4].Image != "u24@20261017" {
		t.Fatalf("legacy inventory fixture: %+v", applied)
	}
	hash, err := spec.Hash(applied)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	store := state.Store{Root: root}
	if err := store.WriteDeployment(state.DeploymentState{Schema: state.DeploymentSchema, BarnVersion: "1.4.0", SpecHash: hash, Resolved: applied, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	host, err := platform.Native()
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range applied.Nodes {
		nodeHash, err := spec.NodeHash(applied, node.Name)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.WriteNode(state.NodeState{
			Schema: state.NodeSchema, BarnVersion: "1.4.0", Node: node.Name, VMUUID: "vm-" + node.Name,
			Phase: state.Stopped, Generation: 1, SpecHash: nodeHash, CreatedAt: now, UpdatedAt: now,
			Invocation: qemu.Invocation{Binary: host.QEMUBinary, Args: []string{"-accel", host.Accelerator}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "lab.yml")
	if err := os.WriteFile(path, []byte(inventory), 0o600); err != nil {
		t.Fatal(err)
	}
	plan := func(args ...string) linuxvm.LifecyclePlan {
		t.Helper()
		var out, errOut bytes.Buffer
		if code := run(append([]string{"plan", "--json"}, args...), &out, &errOut); code != exitOK {
			t.Fatalf("plan %v: %d %s %s", args, code, &out, &errOut)
		}
		var result linuxvm.LifecyclePlan
		if err := json.Unmarshal(out.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	for _, args := range [][]string{nil, {"-f", path}} {
		got := plan(args...)
		if got.Action != "start" || got.Destructive || got.SpecHash != hash || len(got.Start) != len(applied.Nodes) {
			t.Fatalf("plan %v changed the applied lab: %+v", args, got)
		}
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"validate", "--json", "-f", path}, &out, &errOut); code != exitOK {
		t.Fatalf("validate: %d %s %s", code, &out, &errOut)
	}
	var valid validateResult
	if err := json.Unmarshal(out.Bytes(), &valid); err != nil || valid.SpecHash != hash {
		t.Fatalf("validate disagreed with plan: %s %v", &out, err)
	}
	if err := os.WriteFile(path, []byte(inventory+"    10.10.10.15: {nodename: extra}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := plan("-f", path, "extra")
	if got.Action != "converge" || !slices.Equal(got.Create, []string{"extra"}) || len(got.Images) != 1 || !strings.HasPrefix(got.Images[0], "u24@") {
		t.Fatalf("new peer did not inherit the lab default: %+v", got)
	}
	t.Setenv("BARN_IMAGE", "d13")
	got = plan("-f", path, "meta")
	if got.Action != "recreate" || got.WholeDeployment || !slices.Equal(got.Recreate, []string{"meta"}) || len(got.Images) != 1 || !strings.HasPrefix(got.Images[0], "d13@") {
		t.Fatalf("explicit image switch escaped the selected node: %+v", got)
	}
	if got := plan("-f", path, "-I", "u24", "meta"); got.Action != "start" || got.Destructive {
		t.Fatalf("explicit flag did not override BARN_IMAGE: %+v", got)
	}
}
