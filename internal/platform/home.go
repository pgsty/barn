package platform

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"

	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/identity"
)

// AccountHomeDir uses HOME when available and falls back to the login account.
func AccountHomeDir() (string, error) {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home, nil
	}
	current, err := user.Current()
	if err != nil {
		return "", err
	}
	if current.HomeDir == "" {
		return "", errors.New("current user has no home directory")
	}
	return current.HomeDir, nil
}

// BarnHome resolves BARN_HOME (or ~/.barn when unset) through tilde expansion
// and canonical path resolution. It is the single authoritative reader of
// BARN_HOME across state and runtime-path packages.
func BarnHome() (root, canonical, home string, err error) {
	raw := os.Getenv("BARN_HOME")
	if raw == "" {
		home, err = os.UserHomeDir()
		if err != nil {
			return "", "", "", err
		}
		raw = home + "/.barn"
	} else {
		home, _ = AccountHomeDir()
	}
	root, err = fsutil.InputPath(raw, "")
	if err != nil {
		return "", "", "", err
	}
	canonical, err = fsutil.CanonicalPath(root)
	if err != nil {
		return "", "", "", err
	}
	return root, canonical, home, nil
}

// HomeID reads the private marker that follows a home across renames.
// Only explicit writes may create a missing marker.
func HomeID(root string, create bool) (string, error) {
	path := filepath.Join(root, ".barn-home-id")
	data, _, err := fsutil.ReadBoundedRegular(path, 64)
	if errors.Is(err, os.ErrNotExist) && create {
		id, err := identity.NewUUID()
		if err != nil {
			return "", err
		}
		if err = fsutil.AtomicCreate(path, []byte(id), 0600); err == nil {
			return id, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		return HomeID(root, false)
	}
	if err != nil {
		return "", err
	}
	if !identity.ValidUUID(string(data)) {
		return "", fmt.Errorf("invalid Barn home identity in %s", path)
	}
	return string(data), nil
}
