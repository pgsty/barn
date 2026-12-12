package linuxvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pgsty/barn/internal/execx"
	"github.com/pgsty/barn/internal/qemu"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/timejob"
	"github.com/pgsty/barn/internal/timesync"
)

func TestClockIntervalAndSleep(t *testing.T) {
	now := time.Now()
	node := state.NodeState{VMUUID: "id", Process: state.ProcessIdentity{PID: 52}}
	record := clockRecord{UUID: "id", PID: 52, CheckedAt: now}
	if record.due(node, now.Add(299*time.Second), time.Millisecond) {
		t.Fatal("normal access repeated a recent check")
	}
	if !record.due(node, now.Add(5*time.Minute), 0) || !record.due(node, now.Add(-time.Second), 0) || !record.due(node, now.Add(10*time.Second), 5*time.Second) {
		t.Fatal("missed interval, wall clock change or resume")
	}
	node.Process.PID++
	if !record.due(node, now, 0) {
		t.Fatal("old instance throttled a new boot")
	}
	record.PID++
	record.RestorePending = true
	if !record.due(node, now, 0) {
		t.Fatal("missed pending restore")
	}
}

// Hold the VirtIO hello at the other end while attempting foreground work.
// Only a clock client may be busy. The simulated guest never writes host time.
func TestBackgroundVirtIOReleasesDeploymentAndHonorsPolicy(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg, nodes := preparedStartFixture(t)
	root := cfg.Deployment.Root
	store := state.Store{Root: root}
	n := nodes[0]
	n.Runtime.Directory = shortRuntimeBase(t, "barn-clock-")
	n.Runtime.QMP = filepath.Join(n.Runtime.Directory, "qmp.sock")
	ch, err := (qemu.Invocation{}).WithTimeChannel(n.Runtime.QMP)
	if err != nil {
		t.Fatal(err)
	}
	startResizeProcess(t, &n, ch.Args...)
	serveResizeQMP(t, n, func(string) (any, bool) { return nil, true })
	if err = store.WriteNode(n); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", qemu.TimeSocket(n.Runtime.QMP))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	m := Manager{DataRoot: root, Nodes: []string{n.Node}, lookPathFn: func(string) (string, error) { return "", errors.New("no SSH in this fixture") }}
	opt := timesync.Options{Sync: true, Automatic: true, SkipBusy: true, IfDue: true}
	if _, err = timejob.SetPolicy(ctx, root, []string{n.Node}, false); err != nil {
		t.Fatal(err)
	}
	if r, e := m.Time(ctx, opt); e != nil || len(r.Nodes) != 1 || r.Nodes[0].Action != "disabled" {
		t.Fatalf("disabled node: %+v %v", r, e)
	}
	if _, err = timejob.SetPolicy(ctx, root, []string{n.Node}, true); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		report, err := m.Time(ctx, opt)
		if err == nil && (len(report.Nodes) != 1 || report.Nodes[0].Transport != "virtio" || report.Nodes[0].Action != "adjusted") {
			err = fmt.Errorf("unexpected adjustment %+v", report)
		}
		done <- err
	}()
	_ = listener.(*net.UnixListener).SetDeadline(time.Now().Add(4 * time.Second))
	conn, e := listener.Accept()
	if e != nil {
		select {
		case err = <-done:
			t.Fatalf("clock did not connect: %v", err)
		default:
			t.Fatal(e)
		}
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	decoder, encoder := json.NewDecoder(conn), json.NewEncoder(conn)
	var hello struct {
		Op, Nonce string
		Expected  spec.ReadyMarker
	}
	if err = decoder.Decode(&hello); err != nil || hello.Op != "hello" || hello.Nonce == "" || hello.Expected.Node != n.Node || hello.Expected.Generation != n.Generation {
		t.Fatalf("identity handshake: %+v %v", hello, err)
	}
	held, _, err := tryDeploymentLock(root, false)
	if err != nil || held == nil {
		t.Fatalf("waiting for guest blocked the deployment: %v", err)
	}
	if err = held.Release(); err != nil {
		t.Fatal(err)
	}
	if r, e := m.Time(ctx, opt); e != nil || !strings.Contains(r.Message, "another clock check") {
		t.Fatalf("did not coalesce: %+v %v", r, e)
	}
	if err = encoder.Encode(map[string]any{"ready": true, "protocol": 1, "nonce": hello.Nonce}); err != nil {
		t.Fatal(err)
	}
	var status struct{ Op string }
	if err = decoder.Decode(&status); err != nil || status.Op != "status" {
		t.Fatalf("agent status: %v %v", status, err)
	}
	if err = encoder.Encode(map[string]string{"nonce": hello.Nonce}); err != nil {
		t.Fatal(err)
	}
	for i := range 7 {
		var req struct{ Op string }
		if err = decoder.Decode(&req); err != nil {
			t.Fatal(err)
		}
		if i == 3 {
			if req.Op != "set" {
				t.Fatalf("expected correction: %s", req.Op)
			}
			err = encoder.Encode(map[string]bool{"adjusted": true})
		} else {
			if req.Op != "sample" {
				t.Fatal(req.Op)
			}
			now := time.Now()
			if i < 3 {
				now = now.Add(-7 * 24 * time.Hour)
			}
			err = encoder.Encode(map[string]any{"unix_ns": now.UnixNano(), "monotonic_ns": i + 1})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if ClockCheckDue(root, m.Nodes) {
		t.Fatal("fresh result did not suppress access trigger")
	}
	if r, e := m.Time(ctx, opt); e != nil || len(r.Nodes) != 1 || r.Nodes[0].Action != "recent" {
		t.Fatalf("recent check: %+v %v", r, e)
	}
	if _, err = timejob.SetPolicy(ctx, root, nil, false); err != nil {
		t.Fatal(err)
	}
	rows, e := ReadClockStatus(root, timejob.Policy{Enabled: true})
	if e != nil || len(rows) != 2 || rows[0].Transport != "virtio" || rows[0].CheckedAt.IsZero() || !rows[0].Enabled || !rows[1].CheckedAt.IsZero() {
		t.Fatalf("per-node history: %+v %v", rows, e)
	}
	opt.IfDue = false
	if r, e := m.Time(ctx, opt); e != nil || !strings.Contains(r.Message, "disabled") {
		t.Fatalf("global disable: %+v %v", r, e)
	}
	last, err := ReadLastTimeRun(root)
	if err != nil || last == nil || last.Nodes[0].Transport != "virtio" || last.Nodes[0].Action != "adjusted" {
		t.Fatalf("lost clock history: %+v %v", last, err)
	}
}

func TestClockPublicationRejectsConcurrentRestart(t *testing.T) {
	cfg, nodes := preparedStartFixture(t)
	store := state.Store{Root: cfg.Deployment.Root}
	old := nodes[0]
	old.Phase = state.Running
	old.Process.PID = 133
	replacement := old
	replacement.Process.PID++
	if err := store.WriteNode(replacement); err != nil {
		t.Fatal(err)
	}
	report := TimeReport{Automatic: true, Nodes: []TimeNode{{Name: old.Node, Result: timesync.Result{Action: "adjusted"}}}}
	b := clockBatch{store: store, nodes: []state.NodeState{old}, report: &report, records: map[string]clockRecord{}, now: time.Now()}
	if err := b.save(); err != nil || report.Message == "" {
		t.Fatalf("stale publication: %v %v", report, err)
	}
	r, err := readClockRecords(store.Root)
	if err != nil || len(r) != 0 {
		t.Fatal("result crossed a VM restart")
	}
}

func TestClockRetryRequiresUnmeasuredSSHConnectionFailure(t *testing.T) {
	ssh := &execx.CommandError{Binary: "ssh", ExitCode: 255}
	if !retryClockConnection(timesync.Result{Transport: "ssh"}, fmt.Errorf("clock: %w", ssh)) {
		t.Fatal("missed a connection failure before the guest became ready")
	}
	for _, sample := range []timesync.Result{
		{Transport: "virtio"},
		{Transport: "ssh", Before: &timesync.Measurement{}},
		{Transport: "ssh", Before: &timesync.Measurement{}, Action: "adjusted"},
	} {
		if retryClockConnection(sample, ssh) {
			t.Fatalf("unsafe retry after %+v", sample)
		}
	}
	if retryClockConnection(timesync.Result{Transport: "ssh"}, &execx.CommandError{ExitCode: 1}) {
		t.Fatal("retried a guest command error")
	}
}

func TestBootClockBackoff(t *testing.T) {
	for _, test := range []struct {
		name      string
		wantCalls int
	}{{"ready", 2}, {"disabled", 2}, {"still booting", 4}, {"different failure", 1}, {"cancelled", 1}} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				manager := Manager{Nodes: []string{"ready", "slow"}}
				calls := 0
				start := time.Now()
				opts := timesync.Options{Automatic: true, Sync: true, Startup: true}
				report, err := manager.checkBootClocks(ctx, opts, func(m Manager, _ context.Context, o timesync.Options) (TimeReport, error) {
					calls++
					if calls > 1 {
						if len(m.Nodes) != 1 || m.Nodes[0] != "slow" || !o.IfDue || !o.Automatic {
							t.Fatalf("retry scope %v, options %+v", m.Nodes, o)
						}
						if test.name == "ready" || test.name == "disabled" {
							return TimeReport{Nodes: []TimeNode{{Name: "slow", Result: timesync.Result{Action: test.name}}}}, nil
						}
					}
					if test.name == "cancelled" {
						cancel()
					}
					rows := []TimeNode{{Name: "ready"}, {Name: "slow", booting: true}}
					failed := []NodeFailure{{Node: "slow", Stage: "time-sync"}}
					if test.name == "different failure" {
						failed = append(failed, NodeFailure{Node: "ready", Stage: "time-sync"})
					}
					return TimeReport{Nodes: rows}, newPartialError(failed, len(rows))
				})
				if calls != test.wantCalls {
					t.Fatalf("clock checks = %d, want %d", calls, test.wantCalls)
				}
				switch test.name {
				case "cancelled":
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("cancelled: %v", err)
					}
				case "disabled", "ready":
					if err != nil || report.Nodes[0].Action != test.name {
						t.Fatalf("result %+v, %v", report, err)
					}
				default:
					if IsolatedPartial(err) == nil {
						t.Fatalf("lost guest error: %v", err)
					}
				}
				if test.name == "still booting" && time.Since(start) != 19*time.Second {
					t.Fatalf("retry backoff = %v", time.Since(start))
				}
			})
		})
	}
}
