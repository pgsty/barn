package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// UserPath interprets a user-selected path without requiring it to exist.
// Inventory paths use the inventory's directory; CLI paths use the cwd.
func UserPath(path, directory string) (string, error) {
	if path == "" || strings.ContainsAny(path, "\x00\r\n") {
		return "", errors.New("path must be a non-empty single line")
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = home + strings.TrimPrefix(path, "~")
	}
	if !filepath.IsAbs(path) && directory != "" {
		path = directory + "/" + path
	}
	if !strings.Contains(path, "..") {
		return filepath.Abs(path)
	}
	// Join and Abs would erase a link immediately before "..". Follow
	// that directory first, leaving the final entry for the caller to check.
	dir := "/"
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = cwd
	}
	for part := range strings.SplitSeq(path, "/") {
		if part == ".." {
			info, err := os.Lstat(dir)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
			if err == nil && !info.IsDir() {
				dir, err = filepath.EvalSymlinks(dir + "/..")
				if err != nil {
					return "", err
				}
				continue
			}
		}
		dir = filepath.Join(dir, part)
	}
	return dir, nil
}

// CanonicalPath resolves existing directory aliases and preserves any missing
// suffix without creating it. Callers still validate the selected object's type.
func CanonicalPath(path string) (string, error) {
	abs, err := UserPath(path, "")
	if err != nil {
		return "", err
	}
	probe := abs
	missing := make([]string, 0)
	for {
		canonical, evalErr := filepath.EvalSymlinks(probe)
		if evalErr == nil {
			for index := len(missing) - 1; index >= 0; index-- {
				canonical = filepath.Join(canonical, missing[index])
			}
			return canonical, nil
		}
		if !errors.Is(evalErr, os.ErrNotExist) {
			return "", evalErr
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return "", evalErr
		}
		missing = append(missing, filepath.Base(probe))
		probe = parent
	}
}

// CanonicalOrClean is for comparing path hints that may no longer resolve.
// Filesystem operations must use a checked path instead.
func CanonicalOrClean(path string) string {
	if path == "" {
		return ""
	}
	if canonical, err := CanonicalPath(path); err == nil {
		return canonical
	}
	return filepath.Clean(path)
}

// SameDirectory checks the identity of two existing directories through aliases.
func SameDirectory(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil || !first.IsDir() {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
}

// RebaseRootAlias substitutes the verified root only when the entire managed
// suffix matches. Resolving the full path would also follow links inside the
// deployment. Leave mismatches intact for the caller's usual path checks.
func RebaseRootAlias(root, recorded, relative string) string {
	expected := filepath.Join(root, relative)
	if recorded == "" || recorded == expected {
		return recorded
	}
	alias, ok := strings.CutSuffix(recorded, string(filepath.Separator)+relative)
	if !ok || !filepath.IsAbs(alias) || filepath.Clean(alias) != alias || !filepath.IsLocal(relative) {
		return recorded
	}
	if SameDirectory(alias, root) {
		return expected
	}
	return recorded
}

// ResolveParent follows directory aliases while leaving the final entry alone:
// creating a file must not replace an existing file or follow its symlink.
func ResolveParent(path string) (string, error) {
	absolute, err := UserPath(path, "")
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(absolute))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(absolute)), nil
}

// EnsureParent is ResolveParent for a file the user asked Barn to create. It
// creates missing parent directories with private permissions, follows
// directory aliases, and still leaves the final file entry untouched so the
// atomic create/write helpers can protect an existing file or symlink.
func EnsureParent(path string) (string, error) {
	absolute, err := UserPath(path, "")
	if err != nil {
		return "", err
	}
	parent := filepath.Dir(absolute)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	canonical, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(canonical, filepath.Base(absolute)), nil
}
