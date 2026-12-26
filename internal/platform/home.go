package platform

import (
	"errors"
	"os"
	"os/user"

	"github.com/pgsty/barn/internal/fsutil"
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
	root, err = fsutil.UserPath(raw, "")
	if err != nil {
		return "", "", "", err
	}
	canonical, err = fsutil.CanonicalPath(root)
	if err != nil {
		return "", "", "", err
	}
	return root, canonical, home, nil
}
