package linuxvm

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pgsty/barn/internal/execx"
	"github.com/pgsty/barn/internal/identity"
	linuxnet "github.com/pgsty/barn/internal/network/linux"
	"github.com/pgsty/barn/internal/platform"
	"github.com/pgsty/barn/internal/process"
	"github.com/pgsty/barn/internal/qemu"
	"github.com/pgsty/barn/internal/qmp"
)

// BridgeAttachVerifier returns the non-root QEMU bridge-attach smoke callback
// injected into internal/network/linux.Executor so the Linux network backend
// stays decoupled from the QEMU/QMP/process stack.
func BridgeAttachVerifier(runner execx.Runner, lookPath func(string) (string, error)) func(context.Context, string) error {
	return func(ctx context.Context, helper string) error {
		return verifyLinuxBridgeAttach(ctx, runner, lookPath, helper)
	}
}

func waitSmokeQMPIdentity(ctx context.Context, client *qmp.Client, socket, name, uuid string) error {
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		actualName, nameErr := client.QueryName(ctx, socket)
		actualUUID, uuidErr := client.QueryUUID(ctx, socket)
		if nameErr == nil && uuidErr == nil && actualName.Name == name && strings.EqualFold(actualUUID.UUID, uuid) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return errors.New("the test VM did not answer on QMP")
}

func readSmokePID(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, errors.New("the test VM wrote an invalid pidfile")
	}
	return pid, nil
}

func verifyLinuxBridgeAttach(ctx context.Context, runner execx.Runner, lookPath func(string) (string, error), helper string) (returnErr error) {
	if runner == nil {
		return errors.New("bridge attach test requires a command runner")
	}
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	profile, err := platform.Native()
	if err != nil || profile.OS != "linux" {
		return errors.New("the bridge attach test requires native Linux")
	}
	qemuPath, err := platform.FindQEMUBinary(profile, lookPath)
	if err != nil {
		return err
	}
	runtimeDir, err := os.MkdirTemp("/tmp", "barn-network-smoke-")
	if err != nil {
		return err
	}
	if err := os.Chmod(runtimeDir, 0o700); err != nil {
		return err
	}
	qmpPath := filepath.Join(runtimeDir, "qmp.sock")
	pidfile := filepath.Join(runtimeDir, "qemu.pid")
	uuid, err := identity.NewUUID()
	if err != nil {
		return err
	}
	mac, err := identity.MAC("169.254.250.250", identity.NICPrivate)
	if err != nil {
		return err
	}
	name := "barn-network-smoke"
	invocation := (qemu.Invocation{Binary: qemuPath, Args: []string{
		"-name", name, "-uuid", uuid, "-machine", profile.Machine,
		"-accel", profile.Accelerator, "-cpu", profile.CPU, "-m", "128",
		"-display", "none", "-nodefaults", "-no-user-config", "-S",
		"-qmp", "unix:" + qmpPath + ",server=on,wait=off", "-pidfile", pidfile, "-daemonize",
		"-netdev", "bridge,id=private,br=" + linuxnet.BridgeName + ",helper=" + helper,
		"-device", "virtio-net-pci,netdev=private,mac=" + mac,
	}}).WithoutNetworkROM()
	client := &qmp.Client{Timeout: 5 * time.Second}
	pid := 0
	defer func() {
		if pid > 0 && process.Alive(pid) {
			actualName, nameErr := client.QueryName(context.Background(), qmpPath)
			actualUUID, uuidErr := client.QueryUUID(context.Background(), qmpPath)
			if nameErr == nil && uuidErr == nil && actualName.Name == name && strings.EqualFold(actualUUID.UUID, uuid) {
				_ = client.Quit(context.Background(), qmpPath)
			}
			deadline := time.Now().Add(10 * time.Second)
			for process.Alive(pid) && time.Now().Before(deadline) {
				time.Sleep(100 * time.Millisecond)
			}
			if process.Alive(pid) && returnErr == nil {
				returnErr = errors.New("could not confirm that the test VM exited")
				return
			}
		}
		for _, path := range []string{qmpPath, pidfile} {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) && returnErr == nil {
				returnErr = err
			}
		}
		if err := os.Remove(runtimeDir); err != nil && !errors.Is(err, os.ErrNotExist) && returnErr == nil {
			returnErr = err
		}
	}()
	if _, err := runner.Run(ctx, invocation.Binary, invocation.Args...); err != nil {
		return err
	}
	if err := waitSmokeQMPIdentity(ctx, client, qmpPath, name, uuid); err != nil {
		return err
	}
	pid, err = readSmokePID(pidfile)
	if err != nil {
		return err
	}
	identityValue, err := process.Capture(invocation, pid)
	if err != nil || !process.MatchesLive(identityValue, invocation) {
		return errors.New("could not verify the test VM process")
	}
	members, err := runner.Run(ctx, "/usr/sbin/ip", "-o", "link", "show", "master", linuxnet.BridgeName)
	if err != nil || !strings.Contains(string(members.Stdout), "tap") {
		return errors.New("qemu-bridge-helper attached no tap device to barn0")
	}
	if err := client.Quit(ctx, qmpPath); err != nil {
		return err
	}
	deadline := time.Now().Add(10 * time.Second)
	for process.Alive(pid) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if process.Alive(pid) {
		return errors.New("the test VM did not exit after QMP quit")
	}
	pid = 0
	return nil
}
