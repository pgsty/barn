package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUserPathParentAfterDirectoryLink(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Chdir(root)
	if err := os.MkdirAll("storage/nested", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("storage/nested", "link"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", "storage/output"); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "storage", "output")
	for _, path := range []string{"link/../output", "~/link/../output", root + "/link/./../output"} {
		got, err := UserPath(path, "")
		if err != nil || got != want {
			t.Errorf("%s = %q, %v, want %q", path, got, err, want)
		}
	}
	if got, err := EnsureParent("link/../output"); err != nil || got != want {
		t.Fatalf("output link was lost: %q, %v", got, err)
	}
	if _, err := UserPath("storage/output/../lab", ""); err == nil {
		t.Fatal("stepped through a dangling directory link")
	}
}

func TestRebaseRootAliasOnlyMatchesTheRoot(t *testing.T) {
	t.Parallel()
	root, other := t.TempDir(), t.TempDir()
	link := filepath.Join(other, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "keys"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "keys"), filepath.Join(other, "keys")); err != nil {
		t.Fatal(err)
	}
	relative := filepath.Join("keys", "known_hosts")
	if got := RebaseRootAlias(root, filepath.Join(link, relative), relative); got != filepath.Join(root, relative) {
		t.Fatalf("home alias not resolved: %s", got)
	}
	// The same key directory reached through a different home is out of scope.
	foreign := filepath.Join(other, relative)
	if got := RebaseRootAlias(root, foreign, relative); got != foreign {
		t.Fatalf("link below another root accepted: %s", got)
	}
}

func TestUnixModeIncludesSetuidAndSetgid(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	if err := os.WriteFile(path, []byte("x"), 0o750); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := UnixMode(info); got != 0o0750 {
		t.Fatalf("UnixMode = %04o, want 0750", got)
	}
}

func TestValidateRootOwnedDirRejectsNonRootAndSymlink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := ValidateRootOwnedDir(dir, false, nil); err == nil {
		t.Fatal("ValidateRootOwnedDir accepted non-root temp dir")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := ValidateRootOwnedDir(link, false, nil); err == nil {
		t.Fatal("ValidateRootOwnedDir accepted symlink")
	}
	if err := ValidateRootOwnedParents("/usr/bin/env", false, nil); err != nil {
		t.Fatalf("ValidateRootOwnedParents(/usr/bin/env) failed: %v", err)
	}
}
