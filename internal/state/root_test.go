package state

import (
	"os"
	"os/user"
	"path/filepath"
	"testing"
)

func TestDataRootDoesNotDependOnWorkingDirectory(t *testing.T) {
	root := t.TempDir()
	t.Setenv("BARN_HOME", root)
	before, err := ResolveDataRoot()
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	after, err := ResolveDataRoot()
	if err != nil || before != after {
		t.Fatalf("data root after cd = %q, %v; before %q", after, err, before)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, broad := range []string{"/", filepath.Clean(home)} {
		t.Setenv("BARN_HOME", broad)
		if _, err := ResolveDataRoot(); err == nil {
			t.Fatalf("broad root %s accepted", broad)
		}
	}
}

func TestDataRootFollowsFinalDirectorySymlink(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real-state")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "state-alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BARN_HOME", alias)
	resolved, err := ResolveDataRoot()
	if err != nil {
		t.Fatal(err)
	}
	real, err = filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	if resolved != real {
		t.Fatalf("resolved root = %q, want canonical target %q", resolved, real)
	}
}

func TestDataRootResolvesParentAliasBeforeAndAfterCreation(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "storage")
	if err := os.Symlink(base, alias); err != nil {
		t.Fatal(err)
	}
	input, want := filepath.Join(alias, "lab"), filepath.Join(base, "lab")
	t.Setenv("BARN_HOME", input)
	if got, err := ResolveDataRoot(); err != nil || got != want {
		t.Fatalf("new home = %q, %v", got, err)
	}
	if err := os.Mkdir(want, 0700); err != nil {
		t.Fatal(err)
	}
	if got, err := ResolveExplicitDataRoot(input); err != nil || got != want {
		t.Fatalf("existing home = %q, %v", got, err)
	}
}

func TestDataRootRequiresTraversableParents(t *testing.T) {
	parent := t.TempDir()
	alias := filepath.Join(parent, "storage")
	if err := os.Symlink("missing", alias); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{filepath.Join(alias, "lab", "barn"), parent + "/missing/../lab"} {
		t.Setenv("BARN_HOME", root)
		if got, err := ResolveDataRoot(); !os.IsNotExist(err) {
			t.Fatalf("BARN_HOME %s returned %q, %v", root, got, err)
		}
		if got, err := ResolveExplicitDataRoot(root); !os.IsNotExist(err) {
			t.Fatalf("explicit root %s returned %q, %v", root, got, err)
		}
	}
}

func TestDataRootAcceptsUserPathSpellings(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(parent)
	t.Setenv("HOME", parent)
	for _, value := range []string{"./state", "~/state", filepath.Join(parent, "state")} {
		t.Setenv("BARN_HOME", value)
		got, err := ResolveDataRoot()
		if err != nil || got != filepath.Join(parent, "state") {
			t.Fatalf("BARN_HOME=%q: %q, %v", value, got, err)
		}
	}
	for _, value := range []string{".", "~"} {
		t.Setenv("BARN_HOME", value)
		if _, err := ResolveDataRoot(); err == nil {
			t.Fatalf("home directory accepted as data root: %q", value)
		}
	}
}

func TestHomePathsFollowLinkBeforeParent(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "user")
	if err := os.MkdirAll(filepath.Join(home, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("user/sub", filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	alias := base + "/link/.."
	t.Setenv("HOME", alias)
	t.Setenv("BARN_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", alias+"/config")
	for _, resolve := range []func() (string, error){ResolveDataRoot, DefaultUserDataRoot} {
		if root, err := resolve(); err != nil || root != filepath.Join(home, ".barn") {
			t.Errorf("default data root %q, %v", root, err)
		}
	}
	if reg, err := DefaultHomeRegistry(); err != nil || reg.Dir != filepath.Join(home, "config", "barn") {
		t.Errorf("registry %q, %v", reg.Dir, err)
	}
	t.Setenv("BARN_HOME", alias)
	if _, err := ResolveDataRoot(); err == nil {
		t.Error("accepted the user home as the Barn data root")
	}
}

func TestDataRootRejectsAccountHomeWhenHOMEUnset(t *testing.T) {
	current, err := user.Current()
	if err != nil || current.HomeDir == "" {
		t.Skip("OS user database home unavailable")
	}
	t.Setenv("HOME", "")
	if err := os.Unsetenv("HOME"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BARN_HOME", current.HomeDir)
	if _, err := ResolveDataRoot(); err == nil {
		t.Fatalf("account home %s accepted when HOME is unset", current.HomeDir)
	}
	alias := filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(current.HomeDir, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BARN_HOME", alias)
	if _, err := ResolveDataRoot(); err == nil {
		t.Fatalf("symlink to account home %s accepted when HOME is unset", alias)
	}
	parent := t.TempDir()
	real, err := filepath.EvalSymlinks(parent)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BARN_HOME", filepath.Join(parent, "barn-state"))
	if got, err := ResolveDataRoot(); err != nil || got != filepath.Join(real, "barn-state") {
		t.Fatalf("valid explicit BARN_HOME with unset HOME = %q, %v", got, err)
	}
}
