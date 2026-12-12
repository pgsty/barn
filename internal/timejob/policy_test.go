package timejob

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestClockPolicyGlobalAndPerHome(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	root, other := t.TempDir(), t.TempDir()
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	p, e := ReadPolicy()
	if e != nil || !p.Allows(root, "db") {
		t.Fatalf("defaults: %+v %v", p, e)
	}
	if _, err := os.Stat(filepath.Join(dir, "barn")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("status created preferences")
	}
	set := func(enabled bool, names ...string) Policy {
		t.Helper()
		if _, err := SetPolicy(t.Context(), alias, names, enabled); err != nil {
			t.Fatal(err)
		}
		policy, err := ReadPolicy()
		if err != nil {
			t.Fatal(err)
		}
		return policy
	}
	set(false, "db")
	p = set(false, "db")
	if p.Allows(root, "db") || !p.Allows(root, "api") || !p.Allows(other, "db") || len(p.Exceptions(alias)) != 1 {
		t.Fatal(p)
	}
	p = set(false)
	if p.Allows(root, "api") || p.Allows(other, "db") {
		t.Fatal("global off was bypassed")
	}
	set(true, "api")
	p = set(true)
	if p.Allows(root, "db") || !p.Allows(root, "api") {
		t.Fatal("global toggle lost local exception")
	}
	p = set(true, "db")
	if !p.Allows(root, "db") || len(p.Disabled) != 0 {
		t.Fatal(p)
	}
	if err := os.WriteFile(filepath.Join(dir, "barn", "time.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if bad, err := ReadPolicy(); err == nil || bad.Allows(root, "db") {
		t.Fatal("unreadable policy permitted a write")
	}
}

func TestDisableDrainsPendingClockWrite(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	gate, err := LockPolicy(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	_, err = SetPolicy(ctx, root, []string{"db"}, false)
	if e := gate.Release(); e != nil {
		t.Fatal(e)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("disable passed an active writer: %v", err)
	}
	if _, err = SetPolicy(t.Context(), root, []string{"db"}, false); err != nil {
		t.Fatal(err)
	}
	p, err := ReadPolicy()
	if err != nil || p.Allows(root, "db") {
		t.Fatal("worker queued before disable could still write")
	}
}
