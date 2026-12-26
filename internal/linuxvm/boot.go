package linuxvm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/pgsty/barn/internal/image"
	"github.com/pgsty/barn/internal/platform"
	"github.com/pgsty/barn/internal/qemu"
	"github.com/pgsty/barn/internal/state"
)

// A prepared start or offline resize is valid only for the original files.
type bootIdentity struct {
	homeID string
	files  []os.FileInfo
}

func (id bootIdentity) verify(root string, node state.NodeState) error {
	current, err := inspectBootFiles(root, node)
	if err != nil {
		return err
	}
	if id.homeID != current.homeID || !slices.EqualFunc(id.files, current.files, os.SameFile) {
		return fmt.Errorf("home or boot files changed for node %s", node.Node)
	}
	return nil
}

func nextBoot(node state.NodeState) state.NodeState {
	if node.PendingInvocation.Binary != "" {
		node.Invocation = node.PendingInvocation
		node.PendingInvocation = qemu.Invocation{}
	}
	return node
}

func nodeBasePath(root string, n state.NodeState, arch string) (string, error) {
	cache := image.CacheFile(n.Image.Alias, n.Image.Release, arch, n.Image.Digest)
	if !filepath.IsLocal(cache) || strings.Contains(cache, "..") || arch == "" || !validImageDigest(n.Image.Digest) {
		return "", errors.New("invalid base image identity")
	}
	return filepath.Join(root, "images", cache), nil
}

// Read a fixed qcow2 header without following a final-component symlink.
func readQCOWFileHeader(path string, info os.FileInfo) (header [32]byte, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return header, err
	}
	defer func() { _ = f.Close() }()
	return readQCOWHeader(f, info)
}

func rootBackingName(path string, info os.FileInfo) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	header, err := readQCOWHeader(f, info)
	if err != nil {
		return "", err
	}
	offset := binary.BigEndian.Uint64(header[8:16])
	size := binary.BigEndian.Uint32(header[16:20])
	if offset == 0 || offset > uint64(info.Size()) || size == 0 || size > 1023 {
		return "", errors.New("invalid qcow2 backing name")
	}
	name := make([]byte, size)
	if _, err = f.ReadAt(name, int64(offset)); err != nil {
		return "", err
	}
	return string(name), nil
}

func checkStandaloneDisk(path string, info os.FileInfo, capacity int64) error {
	header, err := readQCOWFileHeader(path, info)
	if err != nil {
		return fmt.Errorf("read qcow2 header: %w", err)
	}
	// The shared header reader only needs the first 32 bytes for df.
	// QEMU needs the whole fixed v2 or v3 header to boot.
	if info.Size() < 72 || binary.BigEndian.Uint32(header[4:8]) == 3 && info.Size() < 104 {
		return errors.New("truncated qcow2 header")
	}
	if binary.BigEndian.Uint64(header[8:16]) != 0 || binary.BigEndian.Uint32(header[16:20]) != 0 {
		return errors.New("unexpected backing file")
	}
	if size := int64(binary.BigEndian.Uint64(header[24:32])); size != capacity {
		return fmt.Errorf("virtual size %d differs from recorded size %d", size, capacity)
	}
	return nil
}

func inspectBootFiles(root string, node state.NodeState) (bootIdentity, error) {
	var id bootIdentity
	home, err := os.Lstat(root)
	if err != nil || !home.IsDir() {
		return id, fmt.Errorf("selected home changed before start: %s", root)
	}
	id.homeID, err = platform.HomeID(root, false)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return id, err
	}
	files, err := nodeFilesAtRoot(root, node)
	if err != nil {
		return id, err
	}
	if err := validateNodeStorage(node); err != nil {
		return id, err
	}
	log, ok := strings.CutPrefix(invocationOption(node.Invocation.Args, "-serial"), "file:")
	if !ok {
		return id, errors.New("recorded QEMU invocation has no serial log")
	}
	serial := filepath.Join(filepath.Dir(files.RootDisk), "serial.log")
	if err := checkHomeFile(root, log, serial); err != nil {
		return id, err
	}
	if info, err := os.Lstat(serial); err == nil && !info.Mode().IsRegular() {
		return id, fmt.Errorf("serial log is not a regular file: %s", serial)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return id, err
	}
	base, err := nodeBasePath(root, node, invocationGuestArch(node.Invocation.Binary, node.Invocation.Args))
	if err != nil {
		return id, err
	}
	paths := []string{files.RootDisk, base, files.Seed}
	dataSizes := make(map[string]int64, len(files.DataDisks))
	if files.NVRAM != "" {
		paths = append(paths, files.NVRAM)
	}
	for _, d := range files.DataDisks {
		paths = append(paths, d.Path)
		dataSizes[d.Path] = d.Size
	}
	id.files = append(id.files, home)
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil {
			return id, err
		}
		if !info.Mode().IsRegular() {
			return id, fmt.Errorf("boot file is not a regular file: %s", path)
		}
		if path == base {
			if err := checkStandaloneDisk(path, info, node.Image.VirtualSize); err != nil {
				return id, fmt.Errorf("check base image %s: %w", path, err)
			}
		}
		if size, ok := dataSizes[path]; ok {
			if err := checkStandaloneDisk(path, info, size); err != nil {
				return id, fmt.Errorf("check data disk %s: %w", path, err)
			}
		}
		if path == files.RootDisk {
			backing, err := rootBackingName(path, info)
			if err != nil {
				return id, fmt.Errorf("read backing file for %s: %w", path, err)
			}
			if err := checkHomeFile(root, backing, base); err != nil {
				return id, err
			}
		}
		id.files = append(id.files, info)
	}
	return id, nil
}

// Check the selected, already committed nodes before stopping any of them.
func preflightReboot(store state.Store, names []string) error {
	for _, name := range names {
		node, err := store.ReadNode(name)
		if err != nil {
			return err
		}
		if _, err := inspectBootFiles(store.Root, nextBoot(node)); err != nil {
			return fmt.Errorf("node %s cannot restart: %w", name, err)
		}
	}
	return nil
}
