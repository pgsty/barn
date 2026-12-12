package execx

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDisplayKeepsArgumentsSeparate(t *testing.T) {
	t.Parallel()
	got := Display("qemu-img", "create", "a b", "$(touch nope)")
	if !strings.Contains(got, `"a b"`) || !strings.Contains(got, `"$(touch nope)"`) {
		t.Fatalf("display command did not quote arguments: %s", got)
	}
}

func TestOSRunnerBoundsOutput(t *testing.T) {
	printf, err := exec.LookPath("printf")
	if err != nil {
		t.Skip("printf executable unavailable")
	}
	runner := OSRunner{Timeout: 5 * time.Second, OutputLimit: 32}
	result, err := runner.Run(context.Background(), printf, "%s", strings.Repeat("x", 4096))
	if err != nil {
		t.Fatalf("run printf: %v", err)
	}
	if len(result.Stdout) != 32 || !result.StdoutTruncated || result.StderrTruncated {
		t.Fatalf("stdout length=%d truncated=%t stderrTruncated=%t, want 32/true/false", len(result.Stdout), result.StdoutTruncated, result.StderrTruncated)
	}
}

func TestOSRunnerInheritsProxyEnvironment(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9443")
	printenv, err := exec.LookPath("printenv")
	if err != nil {
		t.Skip("printenv executable unavailable")
	}
	result, err := (OSRunner{Timeout: 5 * time.Second}).Run(context.Background(), printenv, "HTTPS_PROXY")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(result.Stdout)); got != "http://127.0.0.1:9443" {
		t.Fatalf("inherited HTTPS_PROXY = %q", got)
	}
}

func TestOSRunnerPassesExtraFileAsFD3(t *testing.T) {
	t.Parallel()
	catPath, err := exec.LookPath("cat")
	if err != nil {
		t.Skip("cat executable unavailable")
	}
	file, err := os.CreateTemp(t.TempDir(), "fd-input-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Errorf("close extra-file fixture: %v", err)
		}
	})
	if _, err := file.WriteString("inherited-fd-3"); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	result, err := (OSRunner{Timeout: 5 * time.Second}).RunWithExtraFiles(context.Background(), catPath, []*os.File{file}, "/dev/fd/3")
	if err != nil || string(result.Stdout) != "inherited-fd-3" {
		t.Fatalf("extra file result=%q err=%v", result.Stdout, err)
	}
}

func TestOSRunnerPassesMoreThanSixteenExtraFiles(t *testing.T) {
	t.Parallel()
	catPath, err := exec.LookPath("cat")
	if err != nil {
		t.Skip("cat executable unavailable")
	}
	files := make([]*os.File, 17)
	for index := range files {
		file, createErr := os.CreateTemp(t.TempDir(), "fd-input-")
		if createErr != nil {
			t.Fatal(createErr)
		}
		files[index] = file
	}
	t.Cleanup(func() {
		for _, file := range files {
			_ = file.Close()
		}
	})
	if _, err := files[len(files)-1].WriteString("unbounded\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := files[len(files)-1].Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	result, err := (OSRunner{Timeout: 5 * time.Second}).RunWithExtraFiles(context.Background(), catPath, files, "/dev/fd/19")
	if err != nil || string(result.Stdout) != "unbounded\n" {
		t.Fatalf("extra files result=%q, err=%v", result.Stdout, err)
	}
}

func TestCommandErrorNamesProgramAndLastStderrLine(t *testing.T) {
	t.Parallel()
	_, err := (OSRunner{}).Run(context.Background(), "/bin/sh", "-c", "printf 'first\\n\\033[31msecond\\tline\\033[0m\\n' >&2; exit 100")
	var commandErr *CommandError
	if !errors.As(err, &commandErr) {
		t.Fatalf("error = %v", err)
	}
	if got, want := err.Error(), "sh exited with status 100: second line"; got != want {
		t.Fatalf("message = %q, want %q", got, want)
	}
	if tail := commandErr.StderrTail(8); len(tail) != 2 || tail[0] != "first" {
		t.Fatalf("tail = %q", tail)
	}
}

func TestCommandErrorReportsTimeoutAndSignal(t *testing.T) {
	t.Parallel()
	_, err := (OSRunner{Timeout: 50 * time.Millisecond}).Run(context.Background(), "/bin/sleep", "5")
	if err == nil || err.Error() != "sleep timed out after 50ms" {
		t.Fatalf("timeout error = %v", err)
	}
	_, err = (OSRunner{}).Run(context.Background(), "/bin/sh", "-c", "kill -KILL $$")
	if err == nil || err.Error() != "sh was killed by SIGKILL" {
		t.Fatalf("signal error = %v", err)
	}
}

func TestCommandErrorNamesProgramRunThroughSudo(t *testing.T) {
	t.Parallel()
	err := &CommandError{Binary: "/usr/bin/sudo", Args: []string{"-n", "--", "/opt/barn/libexec/barn-hosts-helper", "--target", "/etc/hosts"}, ExitCode: 1, Stderr: "bad target"}
	if got, want := err.Error(), "barn-hosts-helper (via sudo) exited with status 1: bad target"; got != want {
		t.Fatalf("message = %q, want %q", got, want)
	}
}

// A descendant that keeps the output pipe open (as a privileged command does
// under a SIGKILL'd sudo) must not hold the runner past its deadline.
func TestOSRunnerTimeoutIsBoundedByDescendantHoldingPipes(t *testing.T) {
	t.Parallel()
	started := time.Now()
	_, err := (OSRunner{Timeout: 200 * time.Millisecond, WaitDelay: 200 * time.Millisecond}).Run(context.Background(), "/bin/sh", "-c", "/bin/sleep 5 & /bin/sleep 5")
	elapsed := time.Since(started)
	var commandErr *CommandError
	if !errors.As(err, &commandErr) || commandErr.Timeout != 200*time.Millisecond {
		t.Fatalf("timeout error = %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("runner waited %s for a descendant holding its pipes", elapsed)
	}
}

// Cancellation must deliver SIGTERM, which sudo relays to the privileged
// command; a command that exits cleanly on SIGTERM is still a timeout.
func TestOSRunnerCancellationSendsSIGTERM(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "terminated")
	script := "trap 'echo term > \"$1\"; exit 0' TERM; /bin/sleep 5 & wait"
	_, err := (OSRunner{Timeout: 500 * time.Millisecond, WaitDelay: time.Second}).Run(context.Background(), "/bin/sh", "-c", script, "sh", marker)
	var commandErr *CommandError
	if !errors.As(err, &commandErr) || commandErr.Timeout != 500*time.Millisecond {
		t.Fatalf("clean exit after SIGTERM was not reported as a timeout: %v", err)
	}
	if data, readErr := os.ReadFile(marker); readErr != nil || strings.TrimSpace(string(data)) != "term" {
		t.Fatalf("child did not receive SIGTERM: %q %v", data, readErr)
	}
}

func TestDetachedSelfDoesNotWaitForCompletion(t *testing.T) {
	if dir := os.Getenv("BARN_TEST_DETACHED_DIR"); dir != "" {
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(filepath.Join(dir, "release")); err == nil {
				if err := os.WriteFile(filepath.Join(dir, "done"), nil, 0600); err != nil {
					t.Fatal(err)
				}
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("parent waited for worker")
	}
	dir := t.TempDir()
	t.Setenv("BARN_TEST_DETACHED_DIR", dir)
	if err := StartDetachedSelf([]string{"-test.run=^TestDetachedSelfDoesNotWaitForCompletion$"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if _, e := os.Stat(filepath.Join(dir, "done")); e == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("worker did not outlive its launcher")
}
