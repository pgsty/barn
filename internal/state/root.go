package state

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"

	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/platform"
)

func canonicalIfExisting(path string) string {
	if path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	if canonical, err := filepath.EvalSymlinks(abs); err == nil {
		return canonical
	}
	return abs
}

func unsafeRoot(root string, forbidden ...string) bool {
	clean := filepath.Clean(root)
	for _, candidate := range append([]string{"/"}, forbidden...) {
		if candidate == "" {
			continue
		}
		unsafe := filepath.Clean(candidate)
		if unsafe != "." && unsafe != "" && clean == unsafe {
			return true
		}
	}
	return false
}

// ResolveDataRoot implements the complete precedence: BARN_HOME, then
// ~/.barn. It resolves directory aliases before returning the root, refuses
// broad roots, and does not create the directory. An unsupported layout (a
// projects/ registry) is a hard error.
func ResolveDataRoot() (string, error) {
	root, comparisonRoot, home, err := platform.BarnHome()
	if err != nil {
		return "", err
	}
	return validateDataRoot(root, comparisonRoot, home)
}

// ResolveExplicitDataRoot validates an explicit Barn data root path using the
// same symlink, broad-root, and legacy-layout checks as ResolveDataRoot,
// without consulting BARN_HOME.
func ResolveExplicitDataRoot(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("barn data root is empty")
	}
	home, _ := os.UserHomeDir()
	root, err := fsutil.UserPath(raw, "")
	if err != nil {
		return "", err
	}
	comparisonRoot, err := fsutil.CanonicalPath(root)
	if err != nil {
		return "", err
	}
	return validateDataRoot(root, comparisonRoot, home)
}

// DefaultUserDataRoot returns the canonical default ~/.barn path for the
// current user regardless of BARN_HOME.
func DefaultUserDataRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		current, userErr := user.Current()
		if userErr != nil || current.HomeDir == "" {
			if err != nil {
				return "", err
			}
			return "", errors.New("current user has no home directory")
		}
		home = current.HomeDir
	}
	return ResolveExplicitDataRoot(filepath.Join(home, ".barn"))
}

func validateDataRoot(root, comparisonRoot, home string) (string, error) {
	forbidden := make([]string, 0, 2)
	if home != "" {
		forbidden = append(forbidden, canonicalIfExisting(home))
	}
	if current, userErr := user.Current(); userErr == nil && current.HomeDir != "" {
		forbidden = append(forbidden, canonicalIfExisting(current.HomeDir))
	}
	if len(forbidden) == 0 {
		return "", errors.New("cannot resolve user home directory to validate Barn data root")
	}
	if unsafeRoot(comparisonRoot, forbidden...) {
		return "", fmt.Errorf("unsafe broad Barn data root: %s", root)
	}
	finalSymlink := false
	if info, err := os.Lstat(root); err == nil {
		finalSymlink = info.Mode()&os.ModeSymlink != 0
		if finalSymlink {
			if target, statErr := os.Stat(root); statErr != nil {
				return "", statErr
			} else if !target.IsDir() {
				return "", fmt.Errorf("barn data root is not a directory: %s", root)
			}
		} else if !info.IsDir() {
			return "", fmt.Errorf("barn data root is not a directory: %s", root)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		// A missing final entry is fine; setup will create it. Its canonical
		// parent still protects root checks.
	} else {
		return "", err
	}
	if _, err := os.Lstat(filepath.Join(comparisonRoot, "projects")); err == nil {
		return "", fmt.Errorf("%s holds an unsupported multiple-deployment layout; preserve this directory and choose a new empty absolute BARN_HOME for setup/up", comparisonRoot)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if finalSymlink {
		return comparisonRoot, nil
	}
	return root, nil
}
