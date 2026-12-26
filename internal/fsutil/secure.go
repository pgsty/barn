package fsutil

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// EnsurePrivateDir creates path with mode, verifies it is a real directory not
// writable by group or others, and normalizes its permission bits.
func EnsurePrivateDir(path string, mode os.FileMode) error {
	if err := os.MkdirAll(path, mode); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("required path is not a real directory: %s", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("required directory is group/world writable: %s mode=%o", path, info.Mode().Perm())
	}
	return os.Chmod(path, mode)
}

// CheckManagedPath checks every component below the already resolved Barn home. /tmp itself
// can be a symlink on Darwin. A missing suffix is allowed for new targets.
func CheckManagedPath(root, path string) error {
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("path outside Barn home: %s", path)
	}
	p := root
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
			return fmt.Errorf("unsafe path in Barn home: %s", p)
		}
	}
	return nil
}

// NoSymlinks walks upward from path and rejects any existing symlink component.
func NoSymlinks(path string) error {
	for current := filepath.Clean(path); current != "/" && current != "."; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("state path is a symlink: %s", current)
		}
	}
	return nil
}

// openRegularReadOnly opens path without following a final-component symlink
// and without blocking on a FIFO, then validates via fstat that the opened
// descriptor refers to a regular file.
func openRegularReadOnly(path string) (*os.File, os.FileInfo, error) {
	handle, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, nil, fmt.Errorf("path must be a regular non-symlink file: %s: %w", path, err)
		}
		return nil, nil, err
	}
	info, err := handle.Stat()
	if err != nil {
		_ = handle.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = handle.Close()
		return nil, nil, fmt.Errorf("path must be a regular non-symlink file: %s", path)
	}
	return handle, info, nil
}

// ReadBoundedRegular reads a regular non-symlink file capped at maxBytes (when > 0).
// Metadata is obtained via fstat on the opened descriptor so permission checks
// and read bytes always refer to the same inode.
func ReadBoundedRegular(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	handle, info, err := openRegularReadOnly(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = handle.Close() }()
	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, nil, fmt.Errorf("file size %d exceeds limit %d: %s", info.Size(), maxBytes, path)
	}
	reader := io.Reader(handle)
	if maxBytes > 0 {
		reader = io.LimitReader(handle, maxBytes+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, nil, err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, nil, fmt.Errorf("file exceeds %d-byte limit: %s", maxBytes, path)
	}
	return data, info, nil
}

// SHA256Bytes returns the lowercase hexadecimal SHA-256 digest of data.
func SHA256Bytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// SHA256File hashes a regular non-symlink file up to maxBytes (when > 0).
func SHA256File(path string, maxBytes int64) (string, int64, error) {
	handle, info, err := openRegularReadOnly(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = handle.Close() }()
	if maxBytes > 0 && info.Size() > maxBytes {
		return "", 0, fmt.Errorf("file size %d exceeds limit %d: %s", info.Size(), maxBytes, path)
	}
	limit := info.Size() + 1
	if maxBytes > 0 && maxBytes+1 < limit {
		limit = maxBytes + 1
	}
	hash := sha256.New()
	written, err := io.Copy(hash, io.LimitReader(handle, limit))
	if err != nil {
		return "", written, err
	}
	if written != info.Size() {
		return "", written, fmt.Errorf("file size changed while hashing: %s", path)
	}
	return hex.EncodeToString(hash.Sum(nil)), written, nil
}

// AvailableBytes returns the unprivileged available bytes and existing probe
// directory for the filesystem that contains pathname.
func AvailableBytes(pathname string) (uint64, string, error) {
	probe := pathname
	for {
		info, err := os.Lstat(probe)
		if err == nil {
			if !info.IsDir() {
				probe = filepath.Dir(probe)
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return 0, "", err
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return 0, "", err
		}
		probe = parent
	}
	var statistics unix.Statfs_t
	if err := unix.Statfs(probe, &statistics); err != nil {
		return 0, "", err
	}
	return uint64(statistics.Bavail) * uint64(statistics.Bsize), probe, nil
}

// UnixMode returns the permission bits of info combined with its POSIX
// setuid (04000) and setgid (02000) mode bits.
func UnixMode(info os.FileInfo) uint32 {
	mode := uint32(info.Mode().Perm())
	if info.Mode()&os.ModeSetuid != 0 {
		mode |= 0o4000
	}
	if info.Mode()&os.ModeSetgid != 0 {
		mode |= 0o2000
	}
	return mode
}

// ValidateRootOwnedDir verifies that path is an existing real (non-symlink)
// directory owned by root (and group root when requireRootGID is true) and not
// writable by group or others. When lstat is nil, os.Lstat is used.
func ValidateRootOwnedDir(path string, requireRootGID bool, lstat func(string) (os.FileInfo, error)) error {
	if lstat == nil {
		lstat = os.Lstat
	}
	info, err := lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is not a real directory", path)
	}
	statistics, ok := info.Sys().(*syscall.Stat_t)
	if !ok || statistics.Uid != 0 || (requireRootGID && statistics.Gid != 0) || info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is not root-owned and non-writable", path)
	}
	return nil
}

// ValidateRootOwnedParents verifies every ancestor directory of path up to the
// filesystem root with ValidateRootOwnedDir.
func ValidateRootOwnedParents(path string, requireRootGID bool, lstat func(string) (os.FileInfo, error)) error {
	if lstat == nil {
		lstat = os.Lstat
	}
	for parent := filepath.Dir(filepath.Clean(path)); ; parent = filepath.Dir(parent) {
		if err := ValidateRootOwnedDir(parent, requireRootGID, lstat); err != nil {
			return err
		}
		if next := filepath.Dir(parent); next == parent {
			return nil
		}
	}
}

// ShellQuote quotes argument for POSIX shells, leaving safe unquoted tokens bare.
func ShellQuote(argument string) string {
	if argument == "" {
		return "''"
	}
	for _, character := range argument {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || strings.ContainsRune("_@%+=:,./-", character) {
			continue
		}
		return ShellQuoteStrict(argument)
	}
	return argument
}

// ShellQuoteStrict always wraps argument in POSIX single quotes, preserving
// empty values and escaping embedded single quotes for generated scripts and
// remote SSH command lines.
func ShellQuoteStrict(argument string) string {
	return "'" + strings.ReplaceAll(argument, "'", "'\\''") + "'"
}
