// Package snapshot stores immutable, named disk sets under a Barn home.
// Callers serialize operations with the deployment lock.
package snapshot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/naming"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
)

type Manifest struct {
	Schema     int       `json:"schema"`
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Home       string    `json:"home_id"`
	Scope      string    `json:"scope"`
	Created    time.Time `json:"created"`
	Key        string    `json:"key_fingerprint"`
	Nodes      []Node    `json:"nodes"`
	Files      []File    `json:"disks"`
	Bytes      int64     `json:"file_bytes"`
	Persistent int       `json:"persistent_disks"`
}

type Node struct {
	Name          string       `json:"name"`
	UUID          string       `json:"vm_uuid"`
	Generation    uint64       `json:"generation"`
	Created       time.Time    `json:"created"`
	Spec          string       `json:"spec_hash"`
	Compatibility string       `json:"compatibility_hash,omitempty"`
	Guest         string       `json:"guest_spec_hash"`
	Keys          []string     `json:"host_key_fingerprints"`
	Control       bool         `json:"control"`
	Arch          string       `json:"arch"`
	Firmware      string       `json:"firmware"`
	Image         state.Image  `json:"image"`
	Base          string       `json:"base"`
	Shares        []spec.Share `json:"shares,omitempty"`
	Mode          string       `json:"mode"`
	Start         time.Time    `json:"capture_start"`
	End           time.Time    `json:"capture_end"`
}

// Path is relative to the deployment. Restore obtains destinations from the
// current deployment and requires them to match every recorded field.
type File struct {
	Node       string `json:"node"`
	Role       string `json:"role"`
	Name       string `json:"name"`
	Path       string `json:"path"`
	Size       int64  `json:"virtual_bytes"`
	Serial     string `json:"serial,omitempty"`
	Mount      string `json:"mount,omitempty"`
	FS         string `json:"filesystem,omitempty"`
	Persistent bool   `json:"persistent,omitempty"`
	Bytes      int64  `json:"bytes"`
	Digest     string `json:"sha256"`
}

func (f File) Relative() string {
	return filepath.Join("nodes", f.Node, f.Name)
}

func (f File) Valid() bool {
	if !naming.ValidNodeName(f.Node) || f.Size <= 0 {
		return false
	}
	local := f.Path == f.Relative()
	switch f.Role {
	case "root":
		return local && f.Name == "root.qcow2"
	case "seed":
		return local && f.Name == "seed.iso"
	case "nvram":
		return local && f.Name == "nvram.fd"
	case "data":
		name, ok := strings.CutSuffix(f.Name, ".qcow2")
		return ok && name != "root" && naming.ValidDiskName(name) && (local || f.Persistent && f.Path == filepath.Join("disks", f.Node, name, "disk.qcow2"))
	}
	return false
}

func (m Manifest) validate() error {
	bad := fmt.Errorf("invalid snapshot manifest for %q", m.Name)
	if m.Schema != 1 || !identity.ValidUUID(m.ID) || !naming.ValidNodeName(m.Name) || !identity.ValidUUID(m.Home) || m.Key == "" || m.Created.IsZero() || len(m.Nodes) == 0 || (m.Scope != "all" && m.Scope != "group") {
		return bad
	}
	nodes := map[string]bool{}
	seen := map[string]bool{}
	for _, n := range m.Nodes {
		if !naming.ValidNodeName(n.Name) || nodes[n.Name] || !identity.ValidUUID(n.UUID) || n.Spec == "" || len(n.Image.Digest) != 64 || len(n.Keys) == 0 || n.Base == "" || n.Generation == 0 || n.Created.IsZero() || n.Start.IsZero() || n.End.Before(n.Start) || (n.Mode != "live" && n.Mode != "offline") {
			return bad
		}
		nodes[n.Name] = true
	}
	var total int64
	persistent := 0
	for _, f := range m.Files {
		_, err := hex.DecodeString(f.Digest)
		if !f.Valid() || !nodes[f.Node] || seen[f.Relative()] || len(f.Digest) != 64 || err != nil || f.Bytes <= 0 {
			return bad
		}
		seen[f.Relative()] = true
		total += f.Bytes
		if f.Persistent {
			persistent++
		}
	}
	for name := range nodes {
		if !seen[filepath.Join("nodes", name, "root.qcow2")] || !seen[filepath.Join("nodes", name, "seed.iso")] {
			return bad
		}
	}
	if total != m.Bytes || persistent != m.Persistent {
		return bad
	}
	return nil
}

type Store struct{ Root string }

func (s Store) Dir() string            { return filepath.Join(s.Root, "snapshots") }
func (s Store) Saved(id string) string { return filepath.Join(s.Dir(), "saved", id) }
func (s Store) Work() string           { return filepath.Join(s.Dir(), "work") }
func (s Store) Stage() string          { return filepath.Join(s.Work(), "stage") }

// Check every component below the already resolved Barn home. /tmp itself
// can be a symlink on Darwin. A missing suffix is allowed for new targets.
func (s Store) CheckPath(path string) error {
	rel, err := filepath.Rel(s.Root, path)
	if err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("path outside Barn home: %s", path)
	}
	p := s.Root
	for _, component := range strings.Split(rel, string(filepath.Separator)) {
		p = filepath.Join(p, component)
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&022 != 0 || p != path && !info.IsDir() {
			return fmt.Errorf("unsafe snapshot path: %s", p)
		}
	}
	return nil
}

type Stamp struct {
	Device   uint64
	Inode    uint64
	Length   int64
	Modified int64
}

func Stat(path string) (Stamp, error) {
	i, err := os.Lstat(path)
	if err != nil {
		return Stamp{}, err
	}
	st := i.Sys().(*syscall.Stat_t)
	if !i.Mode().IsRegular() || st.Nlink != 1 || int(st.Uid) != os.Geteuid() || i.Mode().Perm()&022 != 0 {
		return Stamp{}, fmt.Errorf("unsafe or linked file: %s", path)
	}
	return Stamp{uint64(st.Dev), uint64(st.Ino), i.Size(), i.ModTime().UnixNano()}, nil
}

type reader struct {
	ctx context.Context
	r   io.Reader
}

func (r reader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
func Digest(ctx context.Context, path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, reader{ctx, f}, make([]byte, 512<<10)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s Store) read(id string) (Manifest, error) {
	var m Manifest
	dir := s.Saved(id)
	if !identity.ValidUUID(id) {
		return m, fmt.Errorf("unknown snapshot directory %q", id)
	}
	path := filepath.Join(dir, "manifest.json")
	if err := s.CheckPath(path); err != nil {
		return m, err
	}
	if err := fsutil.ReadStrictJSON(path, 8<<20, &m); err != nil {
		return m, err
	}
	if m.ID != id {
		return m, fmt.Errorf("snapshot ID mismatch in %s", dir)
	}
	if err := m.validate(); err != nil {
		return m, err
	}
	allowed := map[string]bool{".": true, "manifest.json": false, "nodes": true}
	for _, f := range m.Files {
		allowed[filepath.Dir(f.Relative())] = true
		allowed[f.Relative()] = false
		file := filepath.Join(dir, f.Relative())
		if err := s.CheckPath(file); err != nil {
			return m, err
		}
		stamp, err := Stat(file)
		if err != nil {
			return m, err
		}
		if stamp.Length != f.Bytes {
			return m, fmt.Errorf("snapshot %s length mismatch for %s", m.Name, f.Relative())
		}
	}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		want, ok := allowed[rel]
		if !ok || want != d.IsDir() {
			return fmt.Errorf("unknown snapshot file %s", path)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode().Perm()&077 != 0 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
			return fmt.Errorf("unsafe snapshot permissions on %s", path)
		}
		if !want {
			_, err = Stat(path)
		}
		return err
	})
	return m, err
}

// Entry attributes a fault to its directory even if the manifest cannot be
// decoded. Only entries with nil Err may be used to open a disk.
type Entry struct {
	ID       string
	Manifest Manifest
	Err      error
}

func (s Store) Scan() ([]Entry, error) {
	dir := filepath.Join(s.Dir(), "saved")
	if err := s.CheckPath(dir); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(entries))
	names := map[string]int{}
	for _, e := range entries {
		m, err := s.read(e.Name())
		if !naming.ValidNodeName(m.Name) {
			m.Name = ""
		}
		if m.Name != "" {
			names[m.Name]++
		}
		out = append(out, Entry{ID: e.Name(), Manifest: m, Err: err})
	}
	for i, item := range out {
		if name := item.Manifest.Name; names[name] > 1 {
			out[i].Err = errors.Join(item.Err, fmt.Errorf("duplicate snapshot %s", name))
		}
	}
	return out, nil
}

// List returns readable entries even when another record is damaged.
// Deployment-wide changes must refuse a partial inventory.
func (s Store) List() ([]Manifest, error) {
	entries, err := s.Scan()
	if err != nil {
		return nil, err
	}
	all := []Manifest{}
	var faults []error
	for _, e := range entries {
		if e.Err != nil {
			faults = append(faults, fmt.Errorf("snapshot %q: %w", e.ID, e.Err))
			continue
		}
		all = append(all, e.Manifest)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Created.Before(all[j].Created) })
	return all, errors.Join(faults...)
}

func (s Store) CheckLayout() error {
	if err := s.CheckPath(s.Dir()); err != nil {
		return err
	}
	entries, err := os.ReadDir(s.Dir())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != "saved" || !entry.IsDir() {
			return fmt.Errorf("unexpected or pending snapshot entry %s", entry.Name())
		}
	}
	return nil
}

func move(from, to string) error {
	if _, err := os.Lstat(to); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("destination exists or unavailable: %s", to)
	}
	if err := os.Rename(from, to); err != nil {
		return err
	}
	return errors.Join(fsutil.SyncDir(filepath.Dir(from)), fsutil.SyncDir(filepath.Dir(to)))
}

func (s Store) Delete(m Manifest) error {
	current, err := s.read(m.ID)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, m) {
		return errors.New("snapshot changed before deletion")
	}
	return s.retire(s.Saved(m.ID))
}

func (s Store) Purge() error {
	if err := s.CheckLayout(); err != nil {
		return err
	}
	all, err := s.List()
	if err != nil {
		return err
	}
	for _, m := range all {
		if err := s.Delete(m); err != nil {
			return err
		}
	}
	for _, dir := range []string{filepath.Join(s.Dir(), "saved"), s.Dir()} {
		if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
