// Package runtimepath owns short, user-scoped QMP and pidfile directories.
// Unix socket paths are limited to ~104 bytes on macOS, so runtime state
// lives under XDG_RUNTIME_DIR or a short UID-scoped /tmp root instead of the
// data root.
package runtimepath

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"

	"github.com/pgsty/barn/internal/naming"
	"github.com/pgsty/barn/internal/platform"
)

func barnScope() string {
	_, canonical, _, err := platform.BarnHome()
	if err == nil && canonical != "" {
		return canonical
	}
	return ""
}

const scopeHashDigits = 11

// ScopeName returns the compact runtime directory name ("b" + 11 hex digits)
// derived from one canonical Barn data root.
func ScopeName(canonicalRoot string) string {
	digest := sha256.Sum256([]byte(canonicalRoot))
	return "b" + fmt.Sprintf("%x", digest[:scopeHashDigits/2+scopeHashDigits%2])[:scopeHashDigits]
}

func isCompactScopeName(name string) bool {
	return len(name) == 1+scopeHashDigits && name[0] == 'b' && isLowerHex(name[1:])
}

func compactBaseForScope(root, scope string) string {
	return filepath.Join(root, ScopeName(scope))
}

func compactBase(root string) string {
	return compactBaseForScope(root, barnScope())
}

// scopedBase is the short namespace used below XDG_RUNTIME_DIR. Keep the uid
// argument for callers/tests from the earlier scoped layout; ownership of the
// validated XDG root already supplies the user boundary.
func scopedBase(root string, _ int) string {
	return compactBase(root)
}

func fallbackRoot() string {
	if runtime.GOOS == "darwin" {
		return "/private/tmp"
	}
	return "/tmp"
}

func xdgRoot(uid int) (string, error) {
	configured := os.Getenv("XDG_RUNTIME_DIR")
	if configured == "" {
		return "", os.ErrNotExist
	}
	if !filepath.IsAbs(configured) {
		return "", errors.New("XDG_RUNTIME_DIR must be an absolute path")
	}
	configured = filepath.Clean(configured)
	canonical, err := filepath.EvalSymlinks(configured)
	if err != nil {
		return "", err
	}
	if err := validateOwnedDirectory(canonical, uid); err != nil {
		return "", err
	}
	return canonical, nil
}

func managedBase(path string, uid int) bool {
	if isManagedFallbackBase(path, uid) {
		return true
	}
	root, err := xdgRoot(uid)
	if err != nil {
		return false
	}
	// Existing state may have been planned with a different BARN_HOME. Any
	// previously generated namespace directly below the validated XDG root is
	// still safe to reuse; it is identified by the UID and fixed hash shape.
	return path == root || isScopedXDGBase(path, root, uid)
}

func prunableBase(path string, uid int) bool {
	if isManagedFallbackBase(path, uid) {
		return true
	}
	root, err := xdgRoot(uid)
	return err == nil && isScopedXDGBase(path, root, uid)
}

func isScopedXDGBase(path, root string, uid int) bool {
	if filepath.Dir(path) != root {
		return false
	}
	name := filepath.Base(path)
	if isCompactScopeName(name) {
		return true
	}
	prefix := fmt.Sprintf("barn-%d-", uid)
	suffix := strings.TrimPrefix(name, prefix)
	if suffix == filepath.Base(path) || len(suffix) != 16 {
		return false
	}
	return isLowerHex(suffix)
}

func isLowerHex(value string) bool {
	if value == "" {
		return false
	}
	for _, character := range value {
		if !((character >= '0' && character <= '9') || (character >= 'a' && character <= 'f')) {
			return false
		}
	}
	return true
}

func isManagedFallbackBase(path string, uid int) bool {
	if filepath.Dir(path) != fallbackRoot() {
		return false
	}
	name := filepath.Base(path)
	if isCompactScopeName(name) {
		return true
	}
	if name == "barn-"+fmt.Sprint(uid) {
		return true
	}
	longPrefix := fmt.Sprintf("barn-%d-", uid)
	if suffix := strings.TrimPrefix(name, longPrefix); suffix != name && len(suffix) == 16 && isLowerHex(suffix) {
		return true
	}
	return false
}

func ownerUID(info os.FileInfo) (int, bool) {
	value, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(value.Uid), true
}

func validateOwnedDirectory(path string, uid int) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	owner, ok := ownerUID(info)
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 || !ok || owner != uid {
		return fmt.Errorf("runtime parent must be an owner-%d mode-0700 directory: %s", uid, path)
	}
	return nil
}

func selectedBaseForScope(scope string, uid int) (string, error) {
	if uid < 0 {
		return "", errors.New("runtime UID is invalid")
	}
	if os.Getenv("XDG_RUNTIME_DIR") != "" {
		canonical, err := xdgRoot(uid)
		if err != nil {
			return "", err
		}
		return compactBaseForScope(canonical, scope), nil
	}
	return compactBaseForScope(fallbackRoot(), scope), nil
}

func maxSocketPath() int {
	if runtime.GOOS == "darwin" {
		return 103
	}
	return 107
}

// DirectoryForRoot returns the node's runtime location for an explicit
// canonical Barn data root without creating it.
func DirectoryForRoot(canonicalRoot, node string, uid int) (string, error) {
	base, err := selectedBaseForScope(canonicalRoot, uid)
	if err != nil {
		return "", err
	}
	directory := filepath.Join(base, "barn", node)
	if err := Validate(directory, node, uid); err != nil {
		return "", err
	}
	return directory, nil
}

// Directory returns the node's runtime location without creating it:
// <scoped-base>/barn/<node>, where scoped-base is isolated by BARN_HOME.
func Directory(node string, uid int) (string, error) {
	return DirectoryForRoot(barnScope(), node, uid)
}

// MatchesRootScope reports whether directory is a valid Barn runtime directory
// inside a managed namespace matching canonicalRoot (or a legacy user-scoped base).
func MatchesRootScope(directory, canonicalRoot, node string, uid int) bool {
	if Validate(directory, node, uid) != nil {
		return false
	}
	base := filepath.Dir(filepath.Dir(directory))
	name := filepath.Base(base)
	if !managedBase(base, uid) {
		parent := filepath.Dir(base)
		canonical, err := filepath.EvalSymlinks(parent)
		if !isCompactScopeName(name) || err != nil || canonical != parent || validateOwnedDirectory(parent, uid) != nil {
			return false
		}
	}
	for _, path := range []string{base, filepath.Dir(directory), directory} {
		if err := validateOwnedDirectory(path, uid); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	if isCompactScopeName(name) {
		return canonicalRoot != "" && name == ScopeName(canonicalRoot)
	}
	return true
}

// ListManagedNodeDirs enumerates existing user-owned <base>/barn/<node>
// runtime directories across XDG_RUNTIME_DIR (when active) and the /tmp fallback.
func ListManagedNodeDirs(uid int) ([]string, error) {
	if uid < 0 {
		return nil, errors.New("runtime UID is invalid")
	}
	roots := []string{fallbackRoot()}
	if xdg, err := xdgRoot(uid); err == nil && xdg != fallbackRoot() {
		roots = append([]string{xdg}, roots...)
	}
	seen := make(map[string]struct{})
	var result []string
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			continue
		}
		for _, entry := range entries {
			base := filepath.Join(root, entry.Name())
			if !prunableBase(base, uid) {
				continue
			}
			if validateOwnedDirectory(base, uid) != nil {
				continue
			}
			barnDir := filepath.Join(base, "barn")
			if validateOwnedDirectory(barnDir, uid) != nil {
				continue
			}
			nodeEntries, err := os.ReadDir(barnDir)
			if err != nil {
				continue
			}
			for _, nodeEntry := range nodeEntries {
				nodeName := nodeEntry.Name()
				if !naming.ValidNodeName(nodeName) {
					continue
				}
				nodeDir := filepath.Join(barnDir, nodeName)
				if validateOwnedDirectory(nodeDir, uid) != nil {
					continue
				}
				if Validate(nodeDir, nodeName, uid) != nil {
					continue
				}
				if _, exists := seen[nodeDir]; !exists {
					seen[nodeDir] = struct{}{}
					result = append(result, nodeDir)
				}
			}
		}
	}
	sort.Strings(result)
	return result, nil
}

// Validate proves a persisted runtime path belongs to the node and keeps its
// QMP socket under the platform path limit.
func Validate(directory, node string, uid int) error {
	if !naming.ValidNodeName(node) || uid < 0 || !filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
		return errors.New("runtime directory identity is invalid")
	}
	barnDir := filepath.Dir(directory)
	base := filepath.Dir(barnDir)
	if filepath.Base(directory) != node || filepath.Base(barnDir) != "barn" || base == "/" || base == "." {
		return errors.New("runtime directory does not match the node identity")
	}
	if len(filepath.Join(directory, "qmp.sock")) > maxSocketPath() {
		return errors.New("runtime QMP socket path exceeds the platform limit")
	}
	return nil
}

func ensureOne(path string, uid int, allowCreate bool) error {
	if err := validateOwnedDirectory(path, uid); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) || !allowCreate {
		return err
	}
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return validateOwnedDirectory(path, uid)
}

// Ensure creates only the validated, user-owned runtime chain.
func Ensure(directory string, uid int) error {
	if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
		return errors.New("runtime directory must be a clean absolute path")
	}
	nodeDir := directory
	barnDir := filepath.Dir(nodeDir)
	base := filepath.Dir(barnDir)
	if filepath.Base(barnDir) != "barn" || !naming.ValidNodeName(filepath.Base(nodeDir)) {
		return errors.New("runtime directory has an invalid managed layout")
	}
	allowBaseCreate := managedBase(base, uid)
	if err := ensureOne(base, uid, allowBaseCreate); err != nil {
		return err
	}
	for _, path := range []string{barnDir, nodeDir} {
		if err := ensureOne(path, uid, true); err != nil {
			return err
		}
	}
	return nil
}

// PruneEmptyParents removes only empty managed parents after the node runtime
// directory has gone. It never removes XDG_RUNTIME_DIR itself.
func PruneEmptyParents(directory string, uid int) error {
	if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
		return errors.New("runtime directory must be a clean absolute path")
	}
	barnDir := filepath.Dir(directory)
	base := filepath.Dir(barnDir)
	if filepath.Base(barnDir) != "barn" || !naming.ValidNodeName(filepath.Base(directory)) {
		return errors.New("runtime directory has an invalid managed layout")
	}
	candidates := []string{barnDir}
	if prunableBase(base, uid) {
		candidates = append(candidates, base)
	}
	for _, path := range candidates {
		if err := validateOwnedDirectory(path, uid); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := os.Remove(path); errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
			return nil
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
