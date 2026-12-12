package snapshot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/naming"
)

type Intent struct {
	Action    string   `json:"action"`
	Operation string   `json:"operation"`
	Snapshot  Manifest `json:"snapshot"`
}

type change struct {
	Original  Stamp
	Candidate Stamp
}

func (s Store) Pending() (bool, error) {
	for _, dir := range []string{s.Work(), filepath.Join(s.Dir(), "trash")} {
		if err := s.CheckPath(dir); err != nil {
			return false, err
		}
		info, err := os.Lstat(dir)
		if err == nil {
			if !info.IsDir() {
				return false, fmt.Errorf("unexpected snapshot artifact %s", dir)
			}
			return true, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

func (s Store) Begin(in Intent) error {
	if !identity.ValidUUID(in.Operation) || !identity.ValidUUID(in.Snapshot.ID) {
		return errors.New("invalid snapshot operation")
	}
	for _, n := range in.Snapshot.Nodes {
		if !naming.ValidNodeName(n.Name) {
			return errors.New("invalid node name")
		}
	}
	if err := s.CheckLayout(); err != nil {
		return err
	}
	for _, dir := range []string{s.Dir(), filepath.Join(s.Dir(), "saved"), s.Work()} {
		if err := fsutil.EnsurePrivateDir(dir, 0700); err != nil {
			return err
		}
		if err := fsutil.SyncDir(filepath.Dir(dir)); err != nil {
			return err
		}
	}
	if err := fsutil.WriteJSONAtomic(filepath.Join(s.Work(), "intent.json"), in, 0600); err != nil {
		return err
	}
	for _, dir := range []string{s.Stage(), filepath.Join(s.Stage(), "nodes"), filepath.Join(s.Work(), "undo")} {
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
	}
	for _, n := range in.Snapshot.Nodes {
		if err := os.Mkdir(filepath.Join(s.Stage(), "nodes", n.Name), 0700); err != nil {
			return err
		}
	}
	return fsutil.SyncDir(s.Work())
}

func (s Store) syncStage(m Manifest) error {
	for _, n := range m.Nodes {
		if err := fsutil.SyncDir(filepath.Join(s.Stage(), "nodes", n.Name)); err != nil {
			return err
		}
	}
	return errors.Join(fsutil.SyncDir(filepath.Join(s.Stage(), "nodes")), fsutil.SyncDir(s.Stage()))
}

func (s Store) Publish(m Manifest) error {
	if err := m.validate(); err != nil {
		return err
	}
	if err := fsutil.WriteJSONAtomic(filepath.Join(s.Stage(), "manifest.json"), m, 0600); err != nil {
		return err
	}
	if err := s.syncStage(m); err != nil {
		return err
	}
	if err := move(s.Stage(), s.Saved(m.ID)); err != nil {
		return err
	}
	return s.retire(s.Work())
}

func (s Store) retire(dir string) error {
	if _, err := s.cleanupPaths(dir); err != nil {
		return err
	}
	trash := filepath.Join(s.Dir(), "trash")
	if err := move(dir, trash); err != nil {
		return err
	}
	return s.cleanTrash()
}

func (s Store) paths(f File, index int) (string, string, string) {
	return filepath.Join(s.Root, f.Path), filepath.Join(s.Stage(), f.Relative()), filepath.Join(s.Work(), "undo", fmt.Sprint(index))
}

// Stage all replacements before moving the first original. No cancellation
// point is allowed between the durable switch record and the commit marker.
func (s Store) Restore(ctx context.Context, m Manifest, originals []Stamp) error {
	if len(originals) != len(m.Files) {
		return errors.New("incomplete snapshot targets")
	}
	changes := make([]change, len(m.Files))
	for i, f := range m.Files {
		if !f.Valid() {
			return errors.New("invalid snapshot target")
		}
		active, stage, _ := s.paths(f, i)
		if err := s.CheckPath(active); err != nil {
			return err
		}
		if err := Copy(ctx, filepath.Join(s.Saved(m.ID), f.Relative()), stage); err != nil {
			return err
		}
		digest, err := Digest(ctx, stage)
		if err != nil {
			return err
		}
		if digest != f.Digest {
			return fmt.Errorf("snapshot copy digest mismatch for %s", f.Path)
		}
		candidate, err := Stat(stage)
		if err != nil {
			return err
		}
		if candidate.Device != originals[i].Device {
			return fmt.Errorf("restore across volumes is not supported: %s", f.Path)
		}
		changes[i] = change{originals[i], candidate}
	}
	if err := s.syncStage(m); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkChanges(m, changes, false); err != nil {
		return err
	}
	if err := fsutil.WriteJSONAtomic(filepath.Join(s.Work(), "switch.json"), changes, 0600); err != nil {
		return err
	}
	for i, f := range m.Files {
		active, stage, undo := s.paths(f, i)
		if err := move(active, undo); err != nil {
			return err
		}
		if err := move(stage, active); err != nil {
			return err
		}
	}
	if err := s.checkChanges(m, changes, true); err != nil {
		return err
	}
	return fsutil.AtomicWrite(filepath.Join(s.Work(), "commit"), []byte(m.ID), 0600)
}

func stampOrAbsent(p string) (Stamp, error) {
	st, err := Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return Stamp{}, nil
	}
	return st, err
}

// Check the whole set before replaying any rename. A previous recovery may
// have already put an original back and consumed its candidate.
func (s Store) checkChanges(m Manifest, changes []change, committed bool) error {
	if len(changes) != len(m.Files) {
		return errors.New("incomplete snapshot switch journal")
	}
	zero := Stamp{}
	for i, f := range m.Files {
		active, stage, undo := s.paths(f, i)
		c := changes[i]
		for _, p := range []string{active, stage, undo} {
			if err := s.CheckPath(p); err != nil {
				return err
			}
		}
		a, err := stampOrAbsent(active)
		if err != nil {
			return err
		}
		b, err := stampOrAbsent(stage)
		if err != nil {
			return err
		}
		u, err := stampOrAbsent(undo)
		if err != nil {
			return err
		}
		installed := a == c.Candidate && b == zero && u == c.Original
		initial := a == c.Original && u == zero && (b == c.Candidate || b == zero)
		between := a == zero && u == c.Original && b == c.Candidate
		if c.Original == zero || c.Candidate == zero || c.Original == c.Candidate || (!installed && (committed || !initial && !between)) {
			return fmt.Errorf("unexpected snapshot file identity for %s, preserving restore journal", active)
		}
	}
	return nil
}

// Recover runs under the exclusive deployment lock. Guard verifies instance
// identities and quiescence, or detaches an interrupted online capture.
// Finish invalidates guest observations only for a committed restore.
func (s Store) Recover(guard func(Intent) error, finish func(Intent) error) error {
	pending, err := s.Pending()
	if err != nil || !pending {
		return err
	}
	if err := s.cleanTrash(); err != nil {
		return err
	}
	dir := s.Work()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// Begin writes intent before creating any other file or attaching a
	// device. A kill during that first atomic write can leave only its temp.
	if len(entries) == 1 {
		name := entries[0].Name()
		if suffix, ok := strings.CutPrefix(name, ".intent.json.tmp-"); ok {
			if _, err := strconv.ParseUint(suffix, 10, 64); err == nil {
				path := filepath.Join(dir, name)
				if _, err := Stat(path); err != nil {
					return err
				}
				if err := os.Remove(path); err != nil {
					return err
				}
				entries = nil
			}
		}
	}
	if len(entries) == 0 {
		if err := os.Remove(dir); err != nil {
			return err
		}
		return fsutil.SyncDir(s.Dir())
	}
	var in Intent
	if err := fsutil.ReadStrictJSON(filepath.Join(dir, "intent.json"), 8<<20, &in); err != nil {
		return err
	}
	if !identity.ValidUUID(in.Operation) || !identity.ValidUUID(in.Snapshot.ID) || len(in.Snapshot.Nodes) == 0 {
		return errors.New("invalid snapshot intent")
	}
	if in.Action == "save" {
		if err := guard(in); err != nil {
			return err
		}
		return s.retire(dir)
	}
	if in.Action != "restore" {
		return errors.New("unknown snapshot operation")
	}
	m := in.Snapshot
	if err := m.validate(); err != nil {
		return err
	}
	var changes []change
	err = fsutil.ReadStrictJSON(filepath.Join(dir, "switch.json"), 8<<20, &changes)
	marker, _, readErr := fsutil.ReadBoundedRegular(filepath.Join(dir, "commit"), 64)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return readErr
	}
	committed := readErr == nil
	if committed && string(marker) != m.ID {
		return errors.New("invalid snapshot commit marker")
	}
	if errors.Is(err, os.ErrNotExist) && !committed {
		undo, e := os.ReadDir(filepath.Join(dir, "undo"))
		if (e != nil && !errors.Is(e, os.ErrNotExist)) || len(undo) != 0 {
			return errors.New("snapshot switch journal missing, preserving originals")
		}
		return s.retire(dir)
	}
	if err != nil {
		return err
	}
	saved, err := s.read(m.ID)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(saved, m) {
		return errors.New("snapshot restore journal differs from the saved manifest")
	}
	if err := guard(in); err != nil {
		return err
	}
	if err := s.checkChanges(m, changes, committed); err != nil {
		return err
	}
	if committed {
		if err := finish(in); err != nil {
			return fmt.Errorf("snapshot restored, cleanup pending: %w", err)
		}
	} else {
		for i := len(m.Files) - 1; i >= 0; i-- {
			active, _, undo := s.paths(m.Files[i], i)
			if _, err := os.Lstat(undo); errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err := os.Rename(undo, active); err != nil {
				return err
			}
			if err := errors.Join(fsutil.SyncDir(filepath.Dir(active)), fsutil.SyncDir(filepath.Dir(undo))); err != nil {
				return err
			}
		}
	}
	if err := s.retire(dir); err != nil {
		if committed {
			return fmt.Errorf("snapshot restored, cleanup pending: %w", err)
		}
		return err
	}
	return nil
}
