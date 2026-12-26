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

// ResolveDataRoot implements the complete precedence: BARN_HOME, then
// ~/.barn. It resolves directory aliases before returning the root, refuses
// broad roots, and does not create the directory. An unsupported layout (a
// projects/ registry) is a hard error.
func ResolveDataRoot() (string, error) {
	root, canonical, home, err := platform.BarnHome()
	if err != nil {
		return "", err
	}
	return validateDataRoot(root, canonical, home)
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
	canonical, err := fsutil.CanonicalPath(root)
	if err != nil {
		return "", err
	}
	return validateDataRoot(root, canonical, home)
}

// DefaultUserDataRoot is an optional discovery location. A dangling link has
// no deployment to inspect. ResolveDataRoot still rejects it when selected.
func DefaultUserDataRoot() (string, error) {
	home, err := platform.AccountHomeDir()
	if err != nil {
		return "", err
	}
	root, err := ResolveExplicitDataRoot(home + "/.barn")
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return root, err
}

func validateDataRoot(root, canonical, home string) (string, error) {
	var login string
	if current, err := user.Current(); err == nil {
		login = current.HomeDir
	}
	if home == "" && login == "" {
		return "", errors.New("cannot resolve user home directory to validate Barn data root")
	}
	if canonical == "/" || canonical == fsutil.CanonicalOrClean(home) || canonical == fsutil.CanonicalOrClean(login) {
		return "", fmt.Errorf("unsafe broad Barn data root: %s", root)
	}
	// CanonicalPath preserves a missing suffix for setup. A symlink left
	// at the end of that path is dangling, not a new directory to create.
	info, err := os.Lstat(canonical)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return canonical, nil
	case err != nil:
		return "", err
	case info.Mode()&os.ModeSymlink != 0:
		return "", fmt.Errorf("broken Barn data root link %s: %w", root, os.ErrNotExist)
	case !info.IsDir():
		return "", fmt.Errorf("barn data root is not a directory: %s", root)
	}
	if _, err := os.Lstat(filepath.Join(canonical, "projects")); err == nil {
		return "", fmt.Errorf("%s holds an unsupported multiple-deployment layout; preserve this directory and choose a new empty absolute BARN_HOME for setup/up", canonical)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return canonical, nil
}
