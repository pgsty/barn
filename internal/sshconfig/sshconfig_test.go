package sshconfig

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallIdempotentAndRemovePreservesUserConfig(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.Mkdir(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(sshDir, "config")
	userContent := "Host user-owned\n  HostName example.invalid\n"
	if err := os.WriteFile(configPath, []byte(userContent), 0o644); err != nil {
		t.Fatal(err)
	}
	entry := Entry{
		Name: "lab", Node: "meta", User: "dba", Host: "127.0.0.1", Port: 2222,
		Identity: filepath.Join(home, "key"), HostKeyAlias: "barn-fixture-meta", KnownHosts: filepath.Join(home, "known"),
	}
	first, err := Install(home, entry)
	if err != nil || !first.Changed {
		t.Fatalf("first install = %#v, %v", first, err)
	}
	second, err := Install(home, entry)
	if err != nil || second.Changed {
		t.Fatalf("idempotent install = %#v, %v", second, err)
	}
	for _, pathname := range []string{first.Fragment, first.Config} {
		info, err := os.Lstat(pathname)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("SSH config mode %s = %v, %v", pathname, info, err)
		}
	}
	fragment, _ := os.ReadFile(first.Fragment)
	if !strings.Contains(string(fragment), "Host lab-meta") || !strings.Contains(string(fragment), "StrictHostKeyChecking accept-new") {
		t.Fatalf("fragment = %s", fragment)
	}
	installedConfig, _ := os.ReadFile(configPath)
	if strings.Index(string(installedConfig), "# barn:") > strings.Index(string(installedConfig), "Host user-owned") {
		t.Fatalf("Barn Include was placed inside a user Host stanza:\n%s", installedConfig)
	}
	if ssh, err := exec.LookPath("ssh"); err == nil {
		effective, err := exec.Command(ssh, "-G", "-F", configPath, "lab-meta").CombinedOutput()
		if err != nil || !strings.Contains(string(effective), "hostname 127.0.0.1") || !strings.Contains(string(effective), "port 2222") {
			t.Fatalf("installed config is not globally effective: %v\n%s", err, effective)
		}
	}
	removed, err := Remove(home, entry.Name)
	if err != nil || !removed.Changed {
		t.Fatalf("remove = %#v, %v", removed, err)
	}
	if _, err := os.Lstat(first.Fragment); !os.IsNotExist(err) {
		t.Fatalf("fragment remains: %v", err)
	}
	config, _ := os.ReadFile(configPath)
	if string(config) != userContent {
		t.Fatalf("user config changed: %q", config)
	}
}

func TestInstallThroughLinkedHomeAndSSHDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	home, sshDir := filepath.Join(root, "real-home"), filepath.Join(root, "dotfiles")
	for _, path := range []string{home, sshDir} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	linkedHome := filepath.Join(root, "home")
	for link, target := range map[string]string{linkedHome: home, filepath.Join(home, ".ssh"): sshDir} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	entry := Entry{Name: "lab", Node: "meta", User: "dba", Host: "127.0.0.1", Port: 2222, Identity: filepath.Join(home, "key"), HostKeyAlias: "barn-fixture-meta", KnownHosts: filepath.Join(home, "known")}
	if _, err := Install(linkedHome, entry); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(sshDir, "lab_config")); err != nil {
		t.Fatal(err)
	}
	if _, err := Remove(linkedHome, "lab"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sshDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(linkedHome, entry); err == nil {
		t.Fatal("world-writable SSH directory accepted through link")
	}
}

func TestLinuxFragmentOwnerAfterMovingHome(t *testing.T) {
	t.Parallel()
	home, root := t.TempDir(), t.TempDir()
	entry := Entry{Name: "barn", Node: "meta", User: "dba", Host: "127.0.0.1", Port: 2222,
		Identity: filepath.Join(root, "keys", "id_ed25519"), KnownHosts: filepath.Join(root, "keys", "known_hosts"), HostKeyAlias: "barn-fixture-meta"}
	if _, err := InstallManyForRoot(home, root, []Entry{entry}); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(root, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, root); err != nil {
		t.Fatal(err)
	}
	if result, err := RemoveForRoot(t.Context(), home, "barn", t.TempDir()); err != nil || result.Changed {
		t.Fatalf("foreign home removed the fragment: %+v, %v", result, err)
	}
	other := t.TempDir()
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, root); err != nil {
		t.Fatal(err)
	}
	entry.Node = "other"
	if result, err := InstallLinux(t.Context(), home, other, []Entry{entry}, false); err != nil || result.Changed {
		t.Fatalf("replacement refreshed another home's aliases: %+v, %v", result, err)
	}
	if _, err := os.Lstat(filepath.Join(other, ".barn-home-id")); !os.IsNotExist(err) {
		t.Fatalf("automatic refresh created an identity in an unrelated home: %v", err)
	}
	if _, err := InstallManyForRoot(t.TempDir(), other, []Entry{entry}); err != nil {
		t.Fatal(err)
	}
	if result, err := InstallLinux(t.Context(), home, other, []Entry{entry}, false); err != nil || result.Changed {
		t.Fatalf("different identity refreshed another home's aliases: %+v, %v", result, err)
	}
	if status, err := InspectLinuxFragment(home, "barn"); err != nil || !status.Installed || status.OwnerHome != "" {
		t.Fatalf("stale fragment identified a different home for discovery: %+v, %v", status, err)
	}
	if result, err := RemoveForRoot(t.Context(), home, "barn", other); err != nil || result.Changed {
		t.Fatalf("replacement removed another home's aliases: %+v, %v", result, err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, root); err != nil {
		t.Fatal(err)
	}
	if result, err := RemoveForRoot(t.Context(), home, "barn", target); err != nil || !result.Changed {
		t.Fatalf("owner could not remove the fragment: %+v, %v", result, err)
	}
}

func TestInstallAndRemoveRefuseUnownedFragment(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.Mkdir(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fragment := filepath.Join(sshDir, "lab_config")
	if err := os.WriteFile(fragment, []byte("Host user-owned\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	entry := Entry{Name: "lab", Node: "meta", User: "dba", Host: "127.0.0.1", Port: 2222, Identity: filepath.Join(home, "key"), HostKeyAlias: "barn-fixture-meta", KnownHosts: filepath.Join(home, "known")}
	if _, err := Install(home, entry); err == nil {
		t.Fatal("unowned fragment was overwritten")
	}
	if _, err := Remove(home, entry.Name); err == nil {
		t.Fatal("unowned fragment was removed")
	}
	data, _ := os.ReadFile(fragment)
	if string(data) != "Host user-owned\n" {
		t.Fatalf("unowned fragment changed: %q", data)
	}
}

func TestInstallManyRendersNodeAndPrivateAddressAliases(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	identity := filepath.Join(home, "id_ed25519")
	knownHosts := filepath.Join(home, "known_hosts")
	entries := []Entry{
		{Name: "lab", Node: "meta", Aliases: []string{"meta", "10.10.10.10"}, User: "dba", Host: "127.0.0.1", Port: 2222, Identity: identity, HostKeyAlias: "barn-fixture-meta", KnownHosts: knownHosts},
		{Name: "lab", Node: "node-1", Aliases: []string{"node-1", "10.10.10.11"}, User: "dba", Host: "127.0.0.1", Port: 2223, Identity: identity, HostKeyAlias: "barn-fixture-node-1", KnownHosts: knownHosts},
	}
	result, err := InstallMany(home, entries)
	if err != nil || !result.Changed {
		t.Fatalf("install many = %#v, %v", result, err)
	}
	data, err := os.ReadFile(result.Fragment)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, expected := range []string{
		"Host lab-meta meta 10.10.10.10\n",
		"Host lab-node-1 node-1 10.10.10.11\n",
		"Port 2222\n",
		"Port 2223\n",
	} {
		if !strings.Contains(text, expected) {
			t.Fatalf("multi-node fragment missing %q:\n%s", expected, text)
		}
	}
	second, err := InstallMany(home, entries)
	if err != nil || second.Changed {
		t.Fatalf("idempotent install many = %#v, %v", second, err)
	}
}

func TestInstallManyRejectsDuplicateNodeAndUnsafeAlias(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	base := Entry{Name: "lab", Node: "meta", User: "dba", Host: "127.0.0.1", Port: 2222, Identity: filepath.Join(home, "key"), HostKeyAlias: "barn-fixture-meta", KnownHosts: filepath.Join(home, "known")}
	if _, err := InstallMany(home, []Entry{base, base}); err == nil {
		t.Fatal("duplicate node was accepted")
	}
	base.Aliases = []string{"meta\nInclude /tmp/evil"}
	if _, err := InstallMany(home, []Entry{base}); err == nil {
		t.Fatal("unsafe Host alias was accepted")
	}
}

func TestInstallRefusesMalformedOwnedInclude(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.Mkdir(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	entry := Entry{Name: "lab", Node: "meta", User: "dba", Host: "127.0.0.1", Port: 2222, Identity: filepath.Join(home, "key"), HostKeyAlias: "barn-fixture-meta", KnownHosts: filepath.Join(home, "known")}
	marker := "# barn:include\n"
	if err := os.WriteFile(filepath.Join(sshDir, "config"), []byte(marker+"Host unrelated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(home, entry); err == nil {
		t.Fatal("malformed owned Include block was adopted")
	}
}

func TestInstallRejectsOpenSSHTokenExpansionPaths(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	home := filepath.Join(root, "home%h")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	entry := Entry{Name: "lab", Node: "meta", User: "dba", Host: "127.0.0.1", Port: 2222, Identity: filepath.Join(root, "key"), HostKeyAlias: "barn-fixture-meta", KnownHosts: filepath.Join(root, "known")}
	if _, err := Install(home, entry); err == nil {
		t.Fatal("OpenSSH percent-token home was accepted")
	}
	entry.Identity = filepath.Join(root, "${HOME}-key")
	if _, err := Install(root, entry); err == nil {
		t.Fatal("OpenSSH environment-token identity path was accepted")
	}
	entry.Identity = filepath.Join(root, "key")
	entry.Aliases = []string{"%h"}
	if _, err := Install(root, entry); err == nil {
		t.Fatal("OpenSSH token Host alias was accepted")
	}
}

func TestRemoveValidatesFragmentBeforeChangingConfig(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	entry := Entry{Name: "lab", Node: "meta", User: "dba", Host: "127.0.0.1", Port: 2222, Identity: filepath.Join(home, "key"), HostKeyAlias: "barn-fixture-meta", KnownHosts: filepath.Join(home, "known")}
	installed, err := Install(home, entry)
	if err != nil {
		t.Fatal(err)
	}
	configBefore, _ := os.ReadFile(installed.Config)
	if err := os.WriteFile(installed.Fragment, []byte("Host user-owned\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Remove(home, entry.Name); err == nil {
		t.Fatal("malformed fragment removal succeeded")
	}
	configAfter, _ := os.ReadFile(installed.Config)
	if string(configAfter) != string(configBefore) {
		t.Fatalf("config changed before fragment validation:\n%s", configAfter)
	}
}

func TestLinkedConfigIsNeverEditedAndAcceptsManualInclude(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.Mkdir(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	managed := filepath.Join(home, "dotfiles-ssh-config")
	userContent := "Host user-owned\n  HostName example.invalid\n"
	if err := os.WriteFile(managed, []byte(userContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(managed, filepath.Join(sshDir, "config")); err != nil {
		t.Fatal(err)
	}
	entry := Entry{Name: "barn", Node: "meta", User: "dba", Host: "127.0.0.1", Port: 2222, Identity: filepath.Join(home, "key"), HostKeyAlias: "barn-fixture-meta", KnownHosts: filepath.Join(home, "known")}
	result, err := Install(home, entry)
	if err == nil || !strings.Contains(err.Error(), "managed outside Barn") || !result.Changed {
		t.Fatalf("linked install = %#v, %v", result, err)
	}
	if data, _ := os.ReadFile(managed); string(data) != userContent {
		t.Fatalf("linked config was edited: %q", data)
	}
	if _, err := os.Stat(result.Fragment); err != nil {
		t.Fatalf("fragment not published: %v", err)
	}
	if err := os.WriteFile(managed, []byte("Include ~/.ssh/barn_config\n"+userContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(home, entry); err != nil {
		t.Fatalf("manual Include must satisfy install: %v", err)
	}
	if _, err := Remove(home, "barn"); err != nil {
		t.Fatalf("remove with linked config: %v", err)
	}
	if data, _ := os.ReadFile(managed); !strings.HasPrefix(string(data), "Include ~/.ssh/barn_config") {
		t.Fatalf("linked config was edited on remove: %q", data)
	}
}

func TestInstallAndRenderPlainAcceptMaxNodeNameAndUnderscoreUser(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	longNode := strings.Repeat("n", 63)
	entry := Entry{
		Name: "barn", Node: longNode, Aliases: []string{longNode, "10.10.10.10"},
		User: "_dba", Host: "127.0.0.1", Port: 2222,
		Identity: filepath.Join(home, "key"), HostKeyAlias: "barn-fixture-long", KnownHosts: filepath.Join(home, "known"),
	}
	if _, err := Install(home, entry); err != nil {
		t.Fatalf("Install rejected valid 63-char node or _dba user: %v", err)
	}
	plain, err := RenderPlain([]Entry{entry})
	if err != nil {
		t.Fatalf("RenderPlain failed: %v", err)
	}
	for _, want := range []string{"Host " + longNode + " 10.10.10.10\n", "  User _dba\n", "  HostKeyAlias barn-fixture-long\n"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("RenderPlain missing %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "# barn:begin") || strings.Contains(plain, "barn-"+longNode) {
		t.Fatalf("RenderPlain leaked fragment markers or prefix:\n%s", plain)
	}
}

func TestRenderPlainAndInstallAcceptBracketDirectivePaths(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "work[1]")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	entry := Entry{
		Name: "barn", Node: "meta", Aliases: []string{"meta", "10.10.10.10"},
		User: "dba", Host: "127.0.0.1", Port: 2222,
		Identity: filepath.Join(root, "id_ed25519"), KnownHosts: filepath.Join(root, "known_hosts"),
		HostKeyAlias: "barn-fixture-bracket",
	}
	plain, err := RenderPlain([]Entry{entry})
	if err != nil {
		t.Fatalf("RenderPlain rejected bracket directive path: %v", err)
	}
	if !strings.Contains(plain, `IdentityFile "`+entry.Identity+`"`) {
		t.Fatalf("RenderPlain missing quoted bracket identity:\n%s", plain)
	}
	if ssh, err := exec.LookPath("ssh"); err == nil {
		cfg := filepath.Join(t.TempDir(), "ssh_config")
		if err := os.WriteFile(cfg, []byte(plain), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(ssh, "-G", "-F", cfg, "meta").CombinedOutput()
		if err != nil || !strings.Contains(string(out), "identityfile "+entry.Identity) {
			t.Fatalf("ssh -G rejected bracket directive path: %v\n%s", err, out)
		}
	}
	// Include home paths must still reject glob metacharacters.
	if _, err := Install(root, entry); err == nil {
		t.Fatal("Install accepted bracket glob character in Include home path")
	}
}

func TestInspectLinuxFragmentReadsOwnerAndDoesNotCreateSSHDir(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	status, err := InspectLinuxFragment(home, "barn")
	if err != nil || status.Installed {
		t.Fatalf("absent InspectLinuxFragment = %#v, %v", status, err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".ssh")); !os.IsNotExist(err) {
		t.Fatalf("InspectLinuxFragment created ~/.ssh: %v", err)
	}

	dataRoot := t.TempDir()
	entry := Entry{
		Name: "barn", Node: "meta", Aliases: []string{"meta"},
		User: "dba", Host: "127.0.0.1", Port: 2222,
		Identity:     filepath.Join(dataRoot, "keys", "id_ed25519"),
		KnownHosts:   filepath.Join(dataRoot, "keys", "known_hosts"),
		HostKeyAlias: "barn-fixture-meta",
	}
	if _, err := InstallManyForRoot(home, dataRoot, []Entry{entry}); err != nil {
		t.Fatal(err)
	}
	status, err = InspectLinuxFragment(home, "barn")
	if err != nil || !status.Installed || status.OwnerHome != dataRoot {
		t.Fatalf("installed InspectLinuxFragment = %#v, %v", status, err)
	}

	// Legacy fragments without # barn:root still resolve OwnerHome from keys/id_ed25519.
	if _, err := InstallMany(home, []Entry{entry}); err != nil {
		t.Fatal(err)
	}
	status, err = InspectLinuxFragment(home, "barn")
	if err != nil || !status.Installed || status.OwnerHome != dataRoot {
		t.Fatalf("legacy InspectLinuxFragment = %#v, %v", status, err)
	}
	if result, err := RemoveForRoot(t.Context(), home, "barn", dataRoot); err != nil || result.Changed {
		t.Fatalf("legacy fragment without an identity was removed: %+v, %v", result, err)
	}
}
