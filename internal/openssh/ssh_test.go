package openssh

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSSHArgsAreIsolated(t *testing.T) {
	t.Parallel()
	joined := strings.Join(SSHArgsForInstance("dba", "/key", "/known", HostKeyAlias("fixture-instance"), 2222, "true"), " ")
	for _, expected := range []string{"-F /dev/null", "IdentitiesOnly=yes", "StrictHostKeyChecking=accept-new", `UserKnownHostsFile="/known"`, "dba@127.0.0.1 'true'"} {
		if !strings.Contains(joined, expected) {
			t.Errorf("SSH args missing %q: %s", expected, joined)
		}
	}
	if strings.Contains(joined, "StrictHostKeyChecking=no") {
		t.Fatal("host key checking disabled")
	}
}

func TestSSHArgsTerminateOptionsBeforeTarget(t *testing.T) {
	t.Parallel()
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	args := SSHArgsForInstance("dba", "/dev/null", "/known", HostKeyAlias("fixture-instance"), 2222)
	if len(args) < 2 || args[len(args)-2] != "--" {
		t.Fatalf("missing OpenSSH terminator: %q", args)
	}
	for _, remote := range []string{"-V", "-oHostname=changed.invalid", "-oProxyCommand=printf marker"} {
		probe := append(append([]string{"-G"}, args...), remote)
		output, err := exec.Command(sshPath, probe...).CombinedOutput()
		if err != nil || !strings.Contains(string(output), "hostname 127.0.0.1\n") || strings.Contains(string(output), "proxycommand printf marker") {
			t.Fatalf("remote %q affected local ssh configuration: %v\n%s", remote, err, output)
		}
	}
}

func TestSSHArgsPreserveKnownHostsPathWithSpaces(t *testing.T) {
	t.Parallel()
	knownHosts := filepath.Join(t.TempDir(), "Application Support", "barn", "known_hosts")
	args := SSHArgsForInstance("dba", "/key", knownHosts, HostKeyAlias("fixture-instance"), 2222)
	wantOption := `UserKnownHostsFile="` + knownHosts + `"`
	found := false
	for _, argument := range args {
		found = found || argument == wantOption
	}
	if !found {
		t.Fatalf("quoted known_hosts option missing: %#v", args)
	}
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	output, err := exec.Command(sshPath, append([]string{"-G"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("ssh -G rejected quoted path: %v\n%s", err, output)
	}
	wantEffective := "userknownhostsfile " + knownHosts
	if !strings.Contains(strings.ToLower(string(output)), strings.ToLower(wantEffective)) {
		t.Fatalf("ssh -G split or changed known_hosts path; want %q\n%s", wantEffective, output)
	}
}

func TestQuoteRemotePreservesBoundaries(t *testing.T) {
	t.Parallel()
	got := QuoteRemote([]string{"sh", "-c", "printf '%s' \"$1\"", "sh", "a b;$(touch nope)"})
	want := `'sh' '-c' 'printf '"'"'%s'"'"' "$1"' 'sh' 'a b;$(touch nope)'`
	if got != want {
		t.Fatalf("quoted command:\n got %s\nwant %s", got, want)
	}
}

func TestSSHArgsUseValidatedResolvedUser(t *testing.T) {
	t.Parallel()
	joined := strings.Join(SSHArgsForInstance("operator", "/key", "/known", HostKeyAlias("fixture-instance"), 2222, "true"), " ")
	if !strings.Contains(joined, "operator@127.0.0.1") || strings.Contains(joined, "dba@127.0.0.1") {
		t.Fatalf("custom SSH user was not preserved: %s", joined)
	}
	if args := SSHArgsForInstance("-oProxyCommand=bad", "/key", "/known", HostKeyAlias("fixture-instance"), 2222); args != nil {
		t.Fatalf("unsafe SSH user produced args: %v", args)
	}
	if args := SSHArgsForInstance("dba", "/key", "/known", "", 2222); args != nil {
		t.Fatalf("missing instance alias produced args: %v", args)
	}
}

func TestSSHTrustFollowsInstanceAcrossPortReuse(t *testing.T) {
	t.Parallel()
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("OpenSSH unavailable")
	}
	first := HostKeyAlias("19c45ee4-59b2-49bd-9b6f-ae5529a4f921")
	second := HostKeyAlias("090206e2-c83b-4f99-a85d-99fb0a12d072")
	if first == second || first == "" {
		t.Fatal("different instances share trust")
	}
	for _, port := range []uint16{2222, 2233} {
		args := SSHArgsForInstance("dba", "/key", "/known", first, port)
		output, err := exec.Command(ssh, append([]string{"-G"}, args...)...).CombinedOutput()
		if err != nil || !strings.Contains(string(output), "hostkeyalias "+first) || !strings.Contains(string(output), "stricthostkeychecking accept-new") {
			t.Fatalf("OpenSSH trust config: %v\n%s", err, output)
		}
	}
}
