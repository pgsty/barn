package macvm

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestOpenSSHArgsPinTheInstanceNotTheAddress(t *testing.T) {
	connection := Connection{Name: "dev", User: "barn", Host: "10.10.30.10", Port: 22, PrivateKey: "/VM Lab/id_ed25519", KnownHosts: "/VM Lab/known_hosts", HostKeyAlias: "barn-mac-abc"}
	args := connection.OpenSSHArgs(true)
	joined := strings.Join(args, " ")
	// OpenSSH splits -o values on whitespace: the path must arrive quoted.
	for _, want := range []string{"-F /dev/null", "StrictHostKeyChecking=yes", `UserKnownHostsFile="/VM Lab/known_hosts"`, "GlobalKnownHostsFile=/dev/null", "HostKeyAlias=barn-mac-abc", "IdentitiesOnly=yes", "BatchMode=yes", "ForwardAgent=no", "-t"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %s", want, joined)
		}
	}
	if len(args) < 2 || args[len(args)-2] != "--" || args[len(args)-1] != "barn@10.10.30.10" {
		t.Fatalf("destination is not protected by OpenSSH option terminator: %#v", args)
	}
	if slices.Contains(connection.OpenSSHArgs(false), "-t") {
		t.Fatal("a command session requested a terminal")
	}
}

func TestOpenSSHArgsTerminateOptionsBeforeTarget(t *testing.T) {
	t.Parallel()
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	connection := Connection{User: "barn", Host: "10.10.30.10", PrivateKey: "/dev/null", KnownHosts: "/known", HostKeyAlias: "barn-mac-abc"}
	args := connection.OpenSSHArgs(false)
	if len(args) < 2 || args[len(args)-2] != "--" {
		t.Fatalf("missing OpenSSH terminator: %q", args)
	}
	for _, remote := range []string{"-V", "-oHostname=changed.invalid", "-oProxyCommand=printf marker"} {
		probe := append(append([]string{"-G"}, args...), remote)
		output, err := exec.Command(sshPath, probe...).CombinedOutput()
		if err != nil || !strings.Contains(string(output), "hostname 10.10.30.10\n") || strings.Contains(string(output), "proxycommand printf marker") {
			t.Fatalf("remote %q affected local ssh configuration: %v\n%s", remote, err, output)
		}
	}
}

func TestPinnedHostKeyFollowsTheAlias(t *testing.T) {
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	otherPublic, _, _ := ed25519.GenerateKey(rand.Reader)
	other, _ := ssh.NewPublicKey(otherPublic)
	path := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(path, []byte(knownhosts.Line([]string{"barn-mac-abc"}, key)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	verify, err := pinnedHostKey(path, "barn-mac-abc")
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"10.10.20.10:22", "10.10.99.10:22"} {
		remote, _ := net.ResolveTCPAddr("tcp", address)
		if err := verify(address, remote, key); err != nil {
			t.Fatalf("pinned key rejected at %s: %v", address, err)
		}
	}
	remote, _ := net.ResolveTCPAddr("tcp", "10.10.20.10:22")
	var keyErr *knownhosts.KeyError
	if err := verify("10.10.20.10:22", remote, other); !errors.As(err, &keyErr) {
		t.Fatalf("a different host key was accepted: %v", err)
	}
	if permanentSSHError(&Machine{Name: "dev", User: "barn"}, verify("x", remote, other)) == nil {
		t.Fatal("a host key mismatch was retried as transient")
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := pinnedHostKey(path, "barn-mac-abc"); err == nil {
		t.Fatal("an empty pin file was accepted")
	}
	symlink := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.Symlink(path, symlink); err != nil {
		t.Fatal(err)
	}
	if _, err := pinnedHostKey(symlink, "barn-mac-abc"); err == nil {
		t.Fatal("a symlink known_hosts was accepted")
	}
}

func TestReadPrivateSSHFileRejectsLooseModeAndSymlink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	key := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(key, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readPrivateSSHFile(key); err == nil {
		t.Fatal("world-readable private key was accepted")
	}
	if err := os.Chmod(key, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := readPrivateSSHFile(key); err != nil || string(got) != "secret" {
		t.Fatalf("private key read = %q, %v", got, err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(key, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readPrivateSSHFile(link); err == nil {
		t.Fatal("symlink private key was accepted")
	}
}

func TestGuestBootstrapNamesTheMachine(t *testing.T) {
	script := guestBootstrapScript("barn", "ssh-ed25519 AAAA test", "dev")
	for _, want := range []string{"--set ComputerName 'dev'", "--set LocalHostName 'barn-dev'", "NOPASSWD: ALL", "visudo -cf", "authorized_keys"} {
		if !strings.Contains(script, want) {
			t.Errorf("bootstrap lacks %q", want)
		}
	}
}

func TestSSHMaterialIsNeverRegenerated(t *testing.T) {
	m, _ := testManager(t)
	machine := testMachine(t, m, "dev", "10.10.30.0/24", true)
	dir, _ := m.Store.MachinePath("dev")
	if err := os.Remove(filepath.Join(dir, "id_ed25519")); err != nil {
		t.Fatal(err)
	}
	if err := m.checkSSHMaterial(machine); err == nil || !strings.Contains(err.Error(), "no replacement key was generated") {
		t.Fatalf("missing key: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "id_ed25519")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a replacement key was generated")
	}
}

func TestGuestTransportRelaysThroughAppleNetcat(t *testing.T) {
	if _, err := os.Stat(netcatPath); err != nil || runtime.GOOS != "darwin" {
		t.Skip("requires Apple's " + netcatPath)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		buffer := make([]byte, 5)
		if _, err := io.ReadFull(conn, buffer); err == nil {
			_, _ = conn.Write(append([]byte("echo:"), buffer...))
		}
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	conn, err := dialGuest(context.Background(), "127.0.0.1", port)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 10)
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(conn, reply); err != nil || string(reply) != "echo:hello" {
		t.Fatalf("reply %q %v", reply, err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	// A refused port reports the relay's reason rather than a bare EOF.
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	closedPort := closed.Addr().(*net.TCPAddr).Port
	_ = closed.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	relay, err := dialGuest(ctx, "127.0.0.1", closedPort)
	if err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 1)
	if _, err := relay.Read(buffer); err == nil {
		t.Fatal("read from a refused connection")
	}
	if err := relay.(*processConn).failure(io.EOF); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("relay failure: %v", err)
	}
	_ = relay.Close()
}
