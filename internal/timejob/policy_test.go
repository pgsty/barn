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

func TestEnsureIsSharedAndRespectsPolicy(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, platform := range []string{"darwin", "linux"} {
		home := t.TempDir()
		exe := filepath.Join(home, "barn")
		if err := os.WriteFile(exe, []byte("fixture"), 0700); err != nil {
			t.Fatal(err)
		}
		runner := &jobRunner{}
		job := Manager{OS: platform, Home: home, Executable: exe, DataRoot: filepath.Join(home, "a"), Runner: runner}
		if _, err := SetPolicy(t.Context(), job.DataRoot, nil, false); err != nil {
			t.Fatal(err)
		}
		if err := job.Ensure(t.Context()); err != nil || len(runner.calls) != 0 {
			t.Fatalf("registered disabled job: %v %v", runner.calls, err)
		}
		if _, err := SetPolicy(t.Context(), job.DataRoot, nil, true); err != nil {
			t.Fatal(err)
		}
		if err := job.Ensure(t.Context()); err != nil {
			t.Fatal(err)
		}
		runner.calls = nil
		job.DataRoot = filepath.Join(home, "b")
		if err := job.Ensure(t.Context()); err != nil || len(runner.calls) != 1 {
			t.Fatalf("second home reloaded job: %v %v", runner.calls, err)
		}
	}
}
