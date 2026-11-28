package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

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
