package cloudinit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeGuestFixture(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestControlSSHInstallPreservesPersonalFiles(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "home/dba/.ssh")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	key, config := filepath.Join(dir, "id_ed25519_barn"), filepath.Join(dir, "config")
	personal := filepath.Join(dir, "id_ed25519")
	const userConfig = "Host personal\n  User developer\n"
	writeGuestFixture(t, personal, "personal key")
	writeGuestFixture(t, config, userConfig)
	const public = "ssh-ed25519 AAAAfixture"
	block := RenderControlSSHConfig("dba", []Host{{Name: "meta", Address: "10.10.10.10"}})
	stage := func() {
		writeGuestFixture(t, filepath.Join(root, "control-id_ed25519"), "deployment key")
		writeGuestFixture(t, filepath.Join(root, "control-ssh-config"), block)
	}
	// Substitute guest ownership and Linux-only tools. Keep the real merge,
	// key selection, file checks and publication paths.
	script := strings.NewReplacer("/home/*", root+"/home/*", "/var/lib/barn/", root+"/").Replace(renderControlSSHInstallScript("dba", public+" comment"))
	stubs := `
getent() { echo "dba:x:1000:1000::${HOME}:/bin/bash"; }
readlink() { echo "$3"; }
stat() { case "$3" in */.ssh/*) echo 1000:1000:600;; *) echo 0:0:600;; esac; }
ssh-keygen() { if grep -qx 'deployment key' "$5"; then echo 'ssh-ed25519 AAAAfixture'; else echo 'ssh-ed25519 AAAAother'; fi; }
install() { if [[ "$1" != -d ]]; then cp "$7" "$8"; fi; }
chown() { :; }
ln() { command ln "$3" "$4"; }
`
	run := func(success bool, args ...string) {
		t.Helper()
		cmd := exec.Command("bash", append([]string{"-c", stubs + script, "helper"}, args...)...)
		cmd.Env = append(os.Environ(), "HOME="+filepath.Dir(dir))
		if out, err := cmd.CombinedOutput(); (err == nil) != success {
			t.Fatalf("helper %v: %v %s", args, err, out)
		}
	}
	expect := func(path, want string) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("unexpected %s: %q %v", path, got, err)
		}
	}
	run(false, "--check")
	stage()
	run(true)
	run(true, "--check")
	stage()
	run(true)
	expect(personal, "personal key")
	expect(key, "deployment key")
	expect(config, block+userConfig)
	writeGuestFixture(t, config, "# BEGIN BARN\n"+userConfig)
	stage()
	run(false)
	expect(config, "# BEGIN BARN\n"+userConfig)
	writeGuestFixture(t, config, block+userConfig)
	stage()
	writeGuestFixture(t, key, "unrelated key")
	run(false, "--check")
	run(false)
	if _, err := os.Lstat(filepath.Join(root, "control-id_ed25519")); !os.IsNotExist(err) {
		t.Fatalf("staged key retained after failure: %v", err)
	}
	expect(key, "unrelated key")
	expect(personal, "personal key")
	expect(config, block+userConfig)
	writeGuestFixture(t, key, "deployment key")
	writeGuestFixture(t, config, block+block+userConfig)
	stage()
	run(false)
	expect(config, block+block+userConfig)
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(personal, config); err != nil {
		t.Fatal(err)
	}
	stage()
	run(false)
	expect(personal, "personal key")
}

func TestNetworkAndShareChecksAreReadOnly(t *testing.T) {
	root := t.TempDir()
	writeGuestFixture(t, filepath.Join(root, "address"), "02:00:00:00:00:01\n")
	network := renderPrivateContractScript(PrivateNetwork{MAC: "02:00:00:00:00:01", Address: "10.10.10.11", Prefix: 24, HostAddress: "10.10.10.1"})
	network = strings.NewReplacer("/sys/class/net/*", root, "${actual_mac,,}", "${actual_mac}", "/dev/udp/${expected_host}/9", root+"/changed").Replace(network)
	share := renderShareScript("dba", []Share{{Tag: "barn-0123456789abcdefabcd", Guest: "/mnt/share"}})
	stubs := `
ip(){
  case "$*" in
    "link show dev "*) echo '<BROADCAST,UP,LOWER_UP>' ;;
    "-4 -o address show dev "*) if [[ "$HEALTHY" == yes ]]; then echo '2: eth1 inet 10.10.10.11/24'; fi ;;
    "-4 route show default dev "*) : ;;
    *) touch "$FIXTURE/changed"; exit 1 ;;
  esac
}
resolvectl(){ :; }
mountpoint(){ [[ "$HEALTHY" != no ]]; }
findmnt(){ case "$3" in SOURCE) echo barn-0123456789abcdefabcd;; FSTYPE) echo 9p;; OPTIONS) if [[ "$HEALTHY" == wrong-access ]]; then echo rw,nosuid,nodev,access=any; else echo rw,nosuid,nodev,access=client; fi;; esac; }
realpath(){ echo "$3"; }
runuser(){ [[ "$4" == test ]]; }
mount(){ touch "$FIXTURE/changed"; exit 1; }
`
	for name, script := range map[string]string{"network": network, "share": share} {
		for _, health := range []string{"yes", "no", "wrong-access"} {
			if name == "network" && health == "wrong-access" {
				continue
			}
			cmd := exec.Command("bash", "-c", stubs+script, "helper", "--check")
			cmd.Env = append(os.Environ(), "FIXTURE="+root, "HEALTHY="+health)
			if out, err := cmd.CombinedOutput(); (err == nil) != (health == "yes") {
				t.Fatalf("%s healthy=%s: %v %s", name, health, err, out)
			}
			if _, err := os.Stat(filepath.Join(root, "changed")); !os.IsNotExist(err) {
				t.Fatal("check modified the guest")
			}
		}
	}
}

func TestShareRepairRestoresRequestedMountOptions(t *testing.T) {
	// Exercise the real mount selection and verification against an existing
	// share without editing fstab, probing files or mounting anything.
	preamble, _, ok := strings.Cut(initSharesScript, "for required in ")
	if !ok {
		t.Fatal("missing fstab setup")
	}
	_, body, ok := strings.Cut(initSharesScript, "init_share() {")
	if !ok {
		t.Fatal("missing init_share")
	}
	script := preamble + "init_share() {" + body + `
share_user=dba
realpath(){ echo "$3"; }
readlink(){ echo "$3"; }
mountpoint(){ return 0; }
findmnt(){ case "$3" in SOURCE) echo "$SOURCE";; FSTYPE) echo 9p;; OPTIONS) echo "$OPTIONS";; esac; }
mount(){
  [[ "$1" == -o && "$3" == "$FIXTURE" ]] || exit 82
  echo "$2"
  OPTIONS="access=client,${2#remount,}"
}
umount(){ exit 83; }
check_share_access(){ :; }
init_share barn-test "$FIXTURE" "$READONLY"
`
	for _, tc := range []struct{ options, readonly, source, want string }{
		{"rw,nodev,nosuid,access=client", "true", "barn-test", "remount,ro,nodev,nosuid"},
		{"ro,nodev,nosuid,access=client", "false", "barn-test", "remount,rw,nodev,nosuid"},
		{"ro,access=client", "true", "barn-test", "remount,ro,nodev,nosuid"},
		{"rw,nodev,nosuid,access=client", "false", "barn-test", ""},
		{"rw,access=client", "true", "different", ""},
	} {
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(), "FIXTURE="+t.TempDir(), "SOURCE="+tc.source, "OPTIONS="+tc.options, "READONLY="+tc.readonly)
		out, err := cmd.CombinedOutput()
		if (err != nil) != (tc.source != "barn-test") || strings.TrimSpace(string(out)) != tc.want {
			t.Errorf("%+v: %s %v", tc, out, err)
		}
	}
}
