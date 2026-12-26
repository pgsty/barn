package linuxvm

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/naming"
	"github.com/pgsty/barn/internal/snapshot"
	"github.com/pgsty/barn/internal/state"
)

// DiskBytes counts regular files. AllocatedBytes is the sum of st_blocks,
// not exclusive or reclaimable space on copy-on-write filesystems.
type DiskBytes struct {
	Files          int   `json:"files"`
	VirtualBytes   int64 `json:"virtual_bytes"`
	FileBytes      int64 `json:"file_bytes"`
	AllocatedBytes int64 `json:"allocated_bytes"`
}

type DiskUsageItem struct {
	Category string `json:"category"`
	Path     string `json:"path,omitempty"`
	DiskBytes
}

type DiskUsage struct {
	DataRoot       string          `json:"data_root"`
	AvailableBytes uint64          `json:"available_bytes"`
	Categories     []DiskUsageItem `json:"categories"`
	Total          DiskBytes       `json:"total"`
	Details        []DiskUsageItem `json:"details,omitempty"`
	Warnings       []string        `json:"warnings,omitempty"`
}

func (d *DiskBytes) add(v DiskBytes) error {
	if v.VirtualBytes > math.MaxInt64-d.VirtualBytes || v.FileBytes > math.MaxInt64-d.FileBytes || v.AllocatedBytes > math.MaxInt64-d.AllocatedBytes {
		return errors.New("disk usage total exceeds supported size")
	}
	d.Files += v.Files
	d.VirtualBytes += v.VirtualBytes
	d.FileBytes += v.FileBytes
	d.AllocatedBytes += v.AllocatedBytes
	return nil
}

// Read the fixed qcow2 v2/v3 header, without opening the backing chain or
// taking an image lock on a running guest. This is not an integrity check.
func virtualDiskSize(dir *os.Root, path string, info os.FileInfo) (int64, error) {
	f, err := dir.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	header, err := readQCOWHeader(f, info)
	if err != nil {
		return 0, err
	}
	return int64(binary.BigEndian.Uint64(header[24:32])), nil
}

func readQCOWHeader(f *os.File, info os.FileInfo) (header [32]byte, err error) {
	current, err := f.Stat()
	if err != nil {
		return header, err
	}
	if !os.SameFile(info, current) || !current.Mode().IsRegular() {
		return header, errors.New("file changed during inspection")
	}
	if _, err := io.ReadFull(f, header[:]); err != nil {
		return header, err
	}
	version := binary.BigEndian.Uint32(header[4:8])
	size := binary.BigEndian.Uint64(header[24:32])
	if string(header[:4]) != "QFI\xfb" || (version != 2 && version != 3) || size == 0 || size > math.MaxInt64 {
		return header, errors.New("invalid qcow2 header")
	}
	return header, nil
}

// A retained disk can be reattached directly under disks/. Only its current
// node state tells us whether that file is still detached.
func usageCategory(root, rel string, attached map[string]map[string]bool) (string, error) {
	parts := strings.Split(rel, "/")
	disk := strings.HasSuffix(rel, ".qcow2")
	switch parts[0] {
	case "images":
		return "images", nil
	case "snapshots":
		return "snapshots", nil
	case "snapshot-quarantine":
		return "quarantine", nil
	case "nodes":
		if len(parts) == 3 && disk {
			if parts[2] == "root.qcow2" {
				return "roots", nil
			}
			return "data", nil
		}
	case "disks":
		if len(parts) != 4 || parts[3] != "disk.qcow2" || !naming.ValidNodeName(parts[1]) || !naming.ValidDiskName(parts[2]) {
			break
		}
		name := parts[1]
		if _, seen := attached[name]; !seen {
			path := filepath.Join(root, "nodes", name, "state.json")
			if err := (snapshot.Store{Root: root}).CheckPath(path); err != nil {
				return "other", err
			}
			node, err := (state.Store{Root: root}).ReadNode(name)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "other", fmt.Errorf("cannot read attachment state for %s: %w", name, err)
			}
			attached[name] = map[string]bool{}
			for _, d := range node.DataDisks {
				path := filepath.Join(root, "disks", name, d.Name, "disk.qcow2")
				if d.Persistent && sameHomeFile(root, d.Path, path) {
					attached[name][path] = true
				}
			}
		}
		if attached[name][filepath.Join(root, rel)] {
			return "data", nil
		}
		return "retained", nil
	}
	return "other", nil
}

// InspectDiskUsage is a point-in-time estimate. It creates no deployment,
// takes no lifecycle locks and never enters mac/ or follows a symlink.
func InspectDiskUsage(ctx context.Context, root string, details bool) (DiskUsage, error) {
	report := DiskUsage{DataRoot: root}
	index := map[string]int{}
	for _, name := range []string{"images", "roots", "data", "retained", "snapshots", "quarantine", "other"} {
		index[name] = len(report.Categories)
		report.Categories = append(report.Categories, DiskUsageItem{Category: name})
	}
	available, _, err := fsutil.AvailableBytes(root)
	if err != nil {
		return report, err
	}
	report.AvailableBytes = available
	dir, err := os.OpenRoot(root)
	if errors.Is(err, os.ErrNotExist) {
		return report, nil
	}
	if err != nil {
		return report, err
	}
	defer func() { _ = dir.Close() }()
	seen := map[[2]uint64]bool{}
	attached := map[string]map[string]bool{}
	err = fs.WalkDir(dir.FS(), ".", func(rel string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if rel == "mac" && entry.IsDir() {
			return fs.SkipDir
		}
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		stat := info.Sys().(*syscall.Stat_t)
		if stat.Nlink > 1 {
			key := [2]uint64{uint64(stat.Dev), uint64(stat.Ino)}
			if seen[key] {
				return nil
			}
			seen[key] = true
		}
		category, err := usageCategory(root, rel, attached)
		if err != nil {
			report.Warnings = append(report.Warnings, err.Error())
		}
		v := DiskBytes{Files: 1, FileBytes: info.Size(), AllocatedBytes: stat.Blocks * 512}
		if strings.HasSuffix(rel, ".qcow2") && category != "other" {
			v.VirtualBytes, err = virtualDiskSize(dir, rel, info)
			if err != nil {
				report.Warnings = append(report.Warnings, fmt.Sprintf("%s: virtual size unavailable: %v", rel, err))
			}
		}
		if err := report.Total.add(v); err != nil {
			return err
		}
		if err := report.Categories[index[category]].add(v); err != nil {
			return err
		}
		if details {
			report.Details = append(report.Details, DiskUsageItem{Category: category, Path: rel, DiskBytes: v})
		}
		return nil
	})
	sort.SliceStable(report.Details, func(i, j int) bool { return report.Details[i].AllocatedBytes > report.Details[j].AllocatedBytes })
	return report, err
}
