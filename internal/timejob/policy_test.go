package timejob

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
	if names, err := p.Exceptions(alias); err != nil || p.Allows(root, "db") || !p.Allows(root, "api") || !p.Allows(other, "db") || len(names) != 1 {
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

func TestClockExceptionsAfterMovingHome(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	if _, err := SetPolicy(t.Context(), root, []string{"db"}, false); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "new")
	if err := os.Rename(root, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, root); err != nil {
		t.Fatal(err)
	}
	p, err := ReadPolicy()
	if err != nil || p.Allows(target, "db") || p.Allows(root, "db") || !p.Allows(t.TempDir(), "db") {
		t.Fatalf("moved home lost exceptions: %+v, %v", p, err)
	}
	other := t.TempDir()
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, root); err != nil {
		t.Fatal(err)
	}
	if _, err := SetPolicy(t.Context(), other, nil, true); err != nil {
		t.Fatal(err)
	}
	p, err = ReadPolicy()
	if err != nil || p.Allows(target, "db") || !p.Allows(other, "db") || !p.Allows(root, "db") {
		t.Fatalf("clock exceptions followed a reused path: %+v, %v", p, err)
	}
	p, err = SetPolicy(t.Context(), target, []string{"db"}, true)
	if err != nil || len(p.Disabled) != 0 {
		t.Fatalf("stale clock preferences: %+v, %v", p, err)
	}
}

func TestLegacyClockPolicyUsesRegisteredIdentity(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	reg, err := state.DefaultHomeRegistry()
	if err != nil {
		t.Fatal(err)
	}
	root, other := t.TempDir(), t.TempDir()
	if err := reg.Register(t.Context(), root, "up", ""); err != nil {
		t.Fatal(err)
	}
	path, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	legacy := Policy{Enabled: true, Disabled: map[string][]string{path: {"meta"}}}
	if err := fsutil.WriteJSONAtomic(filepath.Join(reg.Dir, "time.json"), legacy, 0600); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, root); err != nil {
		t.Fatal(err)
	}
	if p, err := ReadPolicy(); err != nil || p.Allows(moved, "meta") {
		t.Fatalf("legacy exceptions lost: %+v, %v", p, err)
	}
	// Reading leaves the legacy file untouched. A blocked migration must
	// leave the old registry mapping intact for a retry.
	gate, err := LockPolicy(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	err = reg.Register(ctx, moved, "start", "")
	if releaseErr := gate.Release(); releaseErr != nil {
		t.Fatal(releaseErr)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("migration skipped the clock lock: %v", err)
	}
	if p, err := ReadPolicy(); err != nil || p.Allows(moved, "meta") {
		t.Fatalf("interrupted migration lost exceptions: %+v, %v", p, err)
	}
	if err := reg.Register(t.Context(), moved, "start", ""); err != nil {
		t.Fatal(err)
	}
	if p, err := ReadPolicy(); err != nil || p.Allows(moved, "meta") {
		t.Fatalf("registry refresh lost the previous path: %+v, %v", p, err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other, root); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(t.Context(), root, "up", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := SetPolicy(t.Context(), moved, nil, true); err != nil {
		t.Fatal(err)
	}
	if p, err := ReadPolicy(); err != nil || !p.Allows(root, "meta") || p.Allows(moved, "meta") {
		t.Fatalf("legacy exceptions moved to another lab: %+v, %v", p, err)
	}
}

func TestClockPolicyRejectsInvalidHomeMarker(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	p, err := SetPolicy(t.Context(), root, []string{"meta"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".barn-home-id"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if p.Allows(root, "meta") {
		t.Fatal("damaged marker re-enabled automatic clock changes")
	}
}

func TestClockPolicyWithLinkedConfigDirectory(t *testing.T) {
	dir, target, root := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	if err := os.Symlink(target, filepath.Join(dir, "barn")); err != nil {
		t.Fatal(err)
	}
	reg, err := state.DefaultHomeRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(t.Context(), root, "up", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := SetPolicy(t.Context(), root, []string{"db"}, false); err != nil {
		t.Fatal(err)
	}
	if p, err := ReadPolicy(); err != nil || p.Allows(root, "db") {
		t.Fatalf("linked preferences: %+v, %v", p, err)
	}
	if err := os.Rename(filepath.Join(target, "time.json"), filepath.Join(target, "real.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.json", filepath.Join(target, "time.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := SetPolicy(t.Context(), root, nil, true); err == nil {
		t.Fatal("followed linked policy file")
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
