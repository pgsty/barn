package snapshot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/state"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

const fixtureID = "301cdb37-5a36-45fb-8431-3b563a07a0a2"

func fixture(t *testing.T) (Store, Manifest) {
	t.Helper()
	s := Store{Root: t.TempDir()}
	now := time.Now().UTC()
	m := Manifest{Schema: 1, ID: fixtureID, Name: "first", Key: "fingerprint", Home: fixtureID, Scope: "all", Created: now}
	for _, name := range []string{"test-a", "test-b"} {
		m.Nodes = append(m.Nodes, Node{Name: name, UUID: fixtureID, Created: now, Start: now, End: now, Mode: "offline", Keys: []string{"key"}, Generation: 1, Spec: "hash", Image: state.Image{Digest: strings.Repeat("a", 64)}, Base: "base"})
		for _, entry := range []struct{ role, file string }{{"root", "root.qcow2"}, {"seed", "seed.iso"}, {"data", "data.qcow2"}, {"nvram", "nvram.fd"}} {
			f := File{Node: name, Role: entry.role, Name: entry.file, Size: 4, Bytes: 4, Digest: fsutil.SHA256Bytes([]byte("snap"))}
			f.Path = f.Relative()
			if f.Role == "data" {
				f.Persistent = true
				f.Path = filepath.Join("disks", name, "data", "disk.qcow2")
				m.Persistent++
			}
			m.Files = append(m.Files, f)
			m.Bytes += 4
		}
	}
	must(t, s.Begin(Intent{Action: "save", Operation: fixtureID, Snapshot: m}))
	for _, f := range m.Files {
		must(t, os.WriteFile(filepath.Join(s.Stage(), f.Relative()), []byte("snap"), 0600))
		live := filepath.Join(s.Root, f.Path)
		must(t, os.MkdirAll(filepath.Dir(live), 0700))
		must(t, os.WriteFile(live, []byte("live"), 0600))
	}
	must(t, s.Publish(m))
	return s, m
}

func cutRestore(t *testing.T, s Store, m Manifest, cut int) {
	t.Helper()
	must(t, s.Begin(Intent{Action: "restore", Operation: fixtureID, Snapshot: m}))
	var changes []change
	for i, f := range m.Files {
		a, b, _ := s.paths(f, i)
		must(t, Copy(t.Context(), filepath.Join(s.Saved(m.ID), f.Relative()), b))
		old, err := Stat(a)
		must(t, err)
		replacement, err := Stat(b)
		must(t, err)
		changes = append(changes, change{old, replacement})
	}
	must(t, fsutil.WriteJSONAtomic(filepath.Join(s.Work(), "switch.json"), changes, 0600))
	for i, f := range m.Files {
		a, b, u := s.paths(f, i)
		if cut == 0 {
			return
		}
		must(t, move(a, u))
		cut--
		if cut == 0 {
			return
		}
		must(t, move(b, a))
		cut--
	}
	if cut > 0 {
		must(t, fsutil.AtomicWrite(filepath.Join(s.Work(), "commit"), []byte(m.ID), 0600))
	}
}
func noOp(Intent) error { return nil }

func TestRecoveryAtEveryRename(t *testing.T) {
	for cut := 0; cut <= 17; cut++ {
		t.Run(fmt.Sprint(cut), func(t *testing.T) {
			s, m := fixture(t)
			cutRestore(t, s, m, cut)
			if cut == 17 {
				if err := s.Recover(noOp, func(Intent) error { return errors.New("interrupted cleanup") }); err == nil {
					t.Fatal("ignored cleanup failure")
				}
			}
			for range 2 {
				must(t, s.Recover(noOp, noOp))
			}
			want := "live"
			if cut == 17 {
				want = "snap"
			}
			for _, f := range m.Files {
				b, err := os.ReadFile(filepath.Join(s.Root, f.Path))
				must(t, err)
				if string(b) != want {
					t.Fatalf("%s=%s, want %s", f.Path, b, want)
				}
			}
			must(t, s.CheckLayout())
		})
	}
}

func TestRecoveryChecksEntireSetBeforeTouchingFiles(t *testing.T) {
	s, m := fixture(t)
	cutRestore(t, s, m, 15)
	broken, _, undo := s.paths(m.Files[0], 0)
	must(t, os.WriteFile(undo, []byte("unrelated"), 0600))
	if err := s.Recover(noOp, noOp); err == nil {
		t.Fatal("accepted modified original")
	}
	b, err := os.ReadFile(broken)
	must(t, err)
	if string(b) != "snap" {
		t.Fatal("moved damaged file")
	}
	last, _, _ := s.paths(m.Files[7], 7)
	if _, err := os.Stat(last); !os.IsNotExist(err) {
		t.Fatal("partial rollback before full verification")
	}
}

func TestSnapshotRefusesUnownedArtifacts(t *testing.T) {
	s, m := fixture(t)
	extra := filepath.Join(s.Saved(m.ID), "user-data")
	must(t, os.WriteFile(extra, []byte("keep"), 0600))
	if err := s.Purge(); err == nil {
		t.Fatal("purged unknown files")
	}
	must(t, os.Remove(extra))
	f := m.Files[0]
	file := filepath.Join(s.Saved(m.ID), f.Relative())
	must(t, os.Remove(file))
	outside := filepath.Join(s.Root, f.Path)
	must(t, os.Symlink(outside, file))
	if err := s.Delete(m); err == nil {
		t.Fatal("accepted symlink")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal(err)
	}
	trash := filepath.Join(s.Dir(), "trash")
	must(t, os.Mkdir(trash, 0700))
	must(t, os.WriteFile(filepath.Join(trash, "user-data"), []byte("keep"), 0600))
	if err := s.Recover(noOp, noOp); err == nil {
		t.Fatal("removed unknown trash")
	}
	if _, err := os.Stat(filepath.Join(trash, "user-data")); err != nil {
		t.Fatal(err)
	}
}

func TestSparseCopyAndCancellation(t *testing.T) {
	root := t.TempDir()
	src, dst := filepath.Join(root, "source"), filepath.Join(root, "copy")
	f, err := os.Create(src)
	must(t, err)
	_, err = f.WriteAt([]byte("hello"), 8<<20)
	must(t, err)
	must(t, f.Close())
	must(t, sparse(t.Context(), src, dst, (8<<20)+5))
	a, err := Digest(t.Context(), src)
	must(t, err)
	b, err := Digest(t.Context(), dst)
	must(t, err)
	if a != b {
		t.Fatal("sparse copy differs")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(Copy(ctx, src, dst+".cancel"), context.Canceled) {
		t.Fatal("cancel ignored")
	}
}

func TestRecoverInterruptedIntentWrite(t *testing.T) {
	s := Store{Root: t.TempDir()}
	must(t, os.MkdirAll(s.Work(), 0700))
	must(t, os.WriteFile(filepath.Join(s.Work(), ".intent.json.tmp-19382"), []byte("{"), 0600))
	must(t, s.Recover(noOp, noOp))
	must(t, s.CheckLayout())
	must(t, os.Mkdir(s.Work(), 0700))
	must(t, os.WriteFile(filepath.Join(s.Work(), ".intent.json.tmp-other"), nil, 0600))
	if err := s.Recover(noOp, noOp); err == nil {
		t.Fatal("removed unrelated file")
	}
}

func TestRecoveryRejectsChangedManifestBeforeSwitchReplay(t *testing.T) {
	s, m := fixture(t)
	cutRestore(t, s, m, 1)
	m.Name = "changed"
	must(t, fsutil.WriteJSONAtomic(filepath.Join(s.Work(), "intent.json"), Intent{Action: "restore", Operation: fixtureID, Snapshot: m}, 0600))
	if err := s.Recover(noOp, noOp); err == nil || !strings.Contains(err.Error(), "manifest") {
		t.Fatalf("different manifest: %v", err)
	}
	active, _, undo := s.paths(m.Files[0], 0)
	if _, err := os.Stat(active); !os.IsNotExist(err) {
		t.Fatal("unexpected rollback")
	}
	if _, err := os.Stat(undo); err != nil {
		t.Fatal(err)
	}
}
