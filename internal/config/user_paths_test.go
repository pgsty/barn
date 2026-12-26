package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestLinkedInventoryResolvesSharesBesideItsTarget(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	inventory := filepath.Join(project, "lab.yml")
	data := `all: {hosts: {10.10.10.10: {vm_shares: [{host: ./src/../code, guest: /src}, {host: ~/shared, guest: /shared}]}}}`
	if err := os.WriteFile(inventory, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "barn.yml")
	if err := os.Symlink(inventory, link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	file, _, err := Discover(root, "barn.yml")
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := file.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	shares := resolved.Nodes[0].Shares
	if len(shares) != 2 || shares[0].Host != filepath.Join(project, "code") || shares[1].Host != filepath.Join(root, "shared") {
		t.Fatalf("inventory-relative sources = %#v", shares)
	}
}

func TestExplicitInventoryCannotSkipMissingDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "barn.yml"), []byte("all: {hosts: {10.10.10.10: {}}}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, path, err := Discover(root, "missing/../barn.yml"); err == nil {
		t.Fatalf("unexpectedly selected %s", path)
	}
}

func TestInventoryAndSharesFollowLinkBeforeParent(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(root, "project")
	if err := os.MkdirAll(filepath.Join(project, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("project/sub", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "workspace", "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../workspace/sub", filepath.Join(project, "shortcut")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "barn.yml"), []byte("wrong inventory"), 0600); err != nil {
		t.Fatal(err)
	}
	data := "all: {hosts: {10.10.10.10: {vm_shares: [{host: shortcut/../code, guest: /src}]}}}"
	if err := os.WriteFile(filepath.Join(project, "barn.yml"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	file, _, err := Discover(root, "link/../barn.yml")
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := file.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if got := resolved.Nodes[0].Shares[0].Host; got != filepath.Join(root, "workspace", "code") {
		t.Fatalf("unexpected share source %s", got)
	}
}

func TestSharedBuildTreeAllowsOverlappingSources(t *testing.T) {
	for _, readonly := range []bool{true, false} {
		data := fmt.Sprintf(`all: {hosts: {
10.10.10.10: {vm_shares: [{host: ./src, guest: /src, readonly: false}, {host: ./src/build, guest: /build}]},
10.10.10.11: {vm_shares: [{host: ./src, guest: /src, readonly: %t}]}
}}`, readonly)
		if _, err := ParseInventory([]byte(data)); err != nil {
			t.Fatalf("shared build tree readonly=%t: %v", readonly, err)
		}
	}
}
