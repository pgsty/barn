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
	"time"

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
