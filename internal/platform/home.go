package platform

import (
	"os"
	"path/filepath"

	"github.com/pgsty/barn/internal/fsutil"
)

// BarnHome resolves BARN_HOME (or ~/.barn when unset) through tilde expansion
// and canonical path resolution. It is the single authoritative reader of
// BARN_HOME across state and runtime-path packages.
func BarnHome() (root, canonical, home string, err error) {
	raw := os.Getenv("BARN_HOME")
	home, homeErr := os.UserHomeDir()
	if raw == "" {
		if homeErr != nil {
			return "", "", "", homeErr
		}
		raw = filepath.Join(home, ".barn")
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
