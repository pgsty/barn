package vm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pgsty/barn/internal/execx"
	"github.com/pgsty/barn/internal/openssh"
	"github.com/pgsty/barn/internal/spec"
)

type refusedSSHRunner struct {
	calls  int
	stderr string
}

func (r *refusedSSHRunner) Run(context.Context, string, ...string) (execx.Result, error) {
	r.calls++
	return execx.Result{Stderr: []byte(r.stderr)}, &execx.CommandError{ExitCode: 255, Stderr: r.stderr}
}

func TestPermanentSSHFailuresDoNotSpendReadinessDeadline(t *testing.T) {
	for _, message := range []string{"Host key verification failed.", "Permission denied (publickey).", "Bad configuration option: unknown"} {
		runner := &refusedSSHRunner{stderr: message}
		lifecycle := Lifecycle{Runner: runner, HostKeyAlias: openssh.HostKeyAlias("fixture-instance")}
		_, err := lifecycle.WaitReady(context.Background(), "ssh", "/key", "/known", 2222, spec.ReadyMarker{}, time.Minute)
		if err == nil || runner.calls != 1 || !strings.Contains(err.Error(), message) {
			t.Fatalf("calls=%d err=%v", runner.calls, err)
		}
	}
}

func TestReadinessTimeoutPreservesSSHReasonAndParentCancellation(t *testing.T) {
	runner := &refusedSSHRunner{stderr: "Connection refused"}
	lifecycle := Lifecycle{Runner: runner, HostKeyAlias: openssh.HostKeyAlias("fixture-instance")}
	_, err := lifecycle.WaitReady(context.Background(), "ssh", "/key", "/known", 2222, spec.ReadyMarker{}, 20*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "within 20ms: Connection refused") {
		t.Fatalf("timeout lost cause: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := lifecycle.WaitReady(ctx, "ssh", "/key", "/known", 2222, spec.ReadyMarker{}, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel=%v", err)
	}
}
