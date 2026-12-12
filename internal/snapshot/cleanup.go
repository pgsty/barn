package snapshot

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/naming"
)

// Keep the ownership record until every other file is gone. If cleanup is
// interrupted we can still distinguish the remaining files from unrelated data.
func (s Store) cleanupPaths(dir string) ([]string, error) {
	if err := s.CheckPath(dir); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	var m Manifest
	var in Intent
	prefix := ""
	record := "manifest.json"
	allowed := map[string]bool{".": true}
	if err := fsutil.ReadStrictJSON(filepath.Join(dir, record), 8<<20, &m); err == nil {
		if err = m.validate(); err != nil {
			return nil, err
		}
	} else if errors.Is(err, os.ErrNotExist) {
		record = "intent.json"
		if err := fsutil.ReadStrictJSON(filepath.Join(dir, record), 8<<20, &in); err != nil {
			return nil, err
		}
		m = in.Snapshot
		if !identity.ValidUUID(in.Operation) || !identity.ValidUUID(m.ID) || (in.Action != "restore" && in.Action != "save") {
			return nil, errors.New("invalid snapshot cleanup record")
		}
		prefix = "stage"
		allowed["stage"] = true
		allowed["undo"] = true
		allowed["stage/manifest.json"] = false
		if in.Action == "restore" {
			allowed["switch.json"] = false
			allowed["commit"] = false
		}
	} else {
		return nil, err
	}
	allowed[record] = false
	allowed[filepath.Join(prefix, "nodes")] = true
	for _, n := range m.Nodes {
		if !naming.ValidNodeName(n.Name) {
			return nil, errors.New("invalid snapshot cleanup node")
		}
		allowed[filepath.Join(prefix, "nodes", n.Name)] = true
	}
	for i, f := range m.Files {
		if !f.Valid() {
			return nil, errors.New("invalid snapshot cleanup file")
		}
		allowed[filepath.Join(prefix, f.Relative())] = false
		if in.Action == "restore" {
			allowed[filepath.Join("undo", strconv.Itoa(i))] = false
		}
	}
	var paths []string
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		rel, _ := filepath.Rel(dir, path)
		isDir, known := allowed[rel]
		if !known && prefix != "" && !d.IsDir() {
			// A killed qemu-img create or atomic journal write can leave its
			// same-directory reservation. Only accept the exact artifact prefix.
			filename := strings.TrimPrefix(d.Name(), ".")
			for _, suffix := range []string{".partial-", ".tmp-"} {
				name, tail, ok := strings.Cut(filename, suffix)
				target, exists := allowed[filepath.Join(filepath.Dir(rel), name)]
				if _, e := strconv.ParseUint(tail, 10, 64); ok && e == nil && exists && !target && d.Name() != filename {
					known = true
				}
			}
		}
		if !known || isDir != d.IsDir() {
			return fmt.Errorf("unexpected file in snapshot cleanup: %s", path)
		}
		if err := s.CheckPath(path); err != nil {
			return err
		}
		if !isDir {
			if _, err := Stat(path); err != nil {
				return err
			}
		}
		if rel != "." && rel != record {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Reverse(paths)
	return append(paths, filepath.Join(dir, record)), nil
}

func (s Store) cleanTrash() error {
	dir := filepath.Join(s.Dir(), "trash")
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	paths, err := s.cleanupPaths(dir)
	if err != nil {
		return err
	}
	for _, path := range paths {
		if err := os.Remove(path); err != nil {
			return err
		}
		if err := fsutil.SyncDir(filepath.Dir(path)); err != nil {
			return err
		}
	}
	if err := os.Remove(dir); err != nil {
		return err
	}
	return fsutil.SyncDir(s.Dir())
}
