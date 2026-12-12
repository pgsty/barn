package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/naming"
)

// Quarantine is a reversible, same-filesystem move out of the managed set.
// Never trust paths from a damaged manifest or walk arbitrary directories.
func (s Store) Quarantine(ctx context.Context, entry Entry, preview bool, expected string) (dest, hash string, err error) {
	if !identity.ValidUUID(entry.ID) {
		return "", "", errors.New("invalid snapshot ID")
	}
	src := s.Saved(entry.ID)
	dest = filepath.Join(s.Root, "snapshot-quarantine", entry.ID)
	for _, p := range []string{src, dest} {
		if err := s.CheckPath(p); err != nil {
			return "", "", err
		}
	}
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		return "", "", fmt.Errorf("quarantine destination already exists or is inaccessible: %s", dest)
	}
	type item struct {
		Path   string
		Stamp  Stamp
		Digest string
	}
	var files []item
	hasManifest := false
	err = filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.CheckPath(path); err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode().Perm()&077 != 0 {
			return fmt.Errorf("unsafe snapshot permissions on %s", path)
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if d.IsDir() {
			if rel != "." && rel != "nodes" && !(len(parts) == 2 && parts[0] == "nodes" && naming.ValidNodeName(parts[1])) {
				return fmt.Errorf("unknown snapshot directory %s", path)
			}
			st := info.Sys().(*syscall.Stat_t)
			files = append(files, item{Path: rel, Stamp: Stamp{Device: uint64(st.Dev), Inode: uint64(st.Ino), Modified: info.ModTime().UnixNano()}})
			return nil
		}
		if rel == "manifest.json" {
			hasManifest = true
		} else if len(parts) != 3 || parts[0] != "nodes" || !validSnapshotFilename(parts[2]) {
			return fmt.Errorf("unknown snapshot file %s", path)
		}
		stamp, err := Stat(path)
		if err != nil {
			return err
		}
		digest, err := Digest(ctx, path)
		if err != nil {
			return err
		}
		files = append(files, item{rel, stamp, digest})
		return nil
	})
	if err != nil {
		return "", "", err
	}
	if !hasManifest {
		return "", "", errors.New("cannot identify a saved snapshot without a manifest")
	}
	if entry.Err == nil {
		bad := false
		digests := map[string]string{}
		for _, file := range files {
			digests[file.Path] = file.Digest
		}
		for _, f := range entry.Manifest.Files {
			if digests[f.Relative()] != f.Digest {
				bad = true
				break
			}
		}
		if !bad {
			return "", "", errors.New("snapshot files are intact, use snapshot delete to remove a healthy snapshot")
		}
	}
	plan, err := json.Marshal([]any{"quarantine", src, dest, files})
	if err != nil {
		return "", "", err
	}
	hash = fsutil.SHA256Bytes(plan)
	if expected != "" && expected != hash {
		return "", "", errors.New("snapshot changed since quarantine preview")
	}
	if preview {
		return dest, hash, nil
	}
	if err := fsutil.EnsurePrivateDir(filepath.Dir(dest), 0700); err != nil {
		return "", "", err
	}
	if err := fsutil.SyncDir(s.Root); err != nil {
		return "", "", err
	}
	return dest, hash, move(src, dest)
}

func validSnapshotFilename(name string) bool {
	switch name {
	case "seed.iso", "nvram.fd", "root.qcow2":
		return true
	}
	disk, ok := strings.CutSuffix(name, ".qcow2")
	return ok && naming.ValidDiskName(disk)
}
