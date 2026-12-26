package linuxvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/pgsty/barn/internal/execx"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/lock"
	"github.com/pgsty/barn/internal/openssh"
	"github.com/pgsty/barn/internal/process"
	"github.com/pgsty/barn/internal/qemu"
	"github.com/pgsty/barn/internal/qmp"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/timejob"
	"github.com/pgsty/barn/internal/timesync"
	"github.com/pgsty/barn/internal/vm"
)

type TimeNode struct {
	Name string `json:"name"`
	timesync.Result
	Error   string `json:"error,omitempty"`
	Reason  string `json:"reason,omitempty"`
	booting bool   // transient transport failure before the first sample, never persisted
}

type TimeReport struct {
	Source    string     `json:"source"`
	Automatic bool       `json:"automatic"`
	Nodes     []TimeNode `json:"nodes"`
	Message   string     `json:"message,omitempty"`
}

type clockRecord struct {
	Transport      string    `json:"transport,omitempty"`
	OffsetMS       float64   `json:"offset_ms,omitempty"`
	CheckedAt      time.Time `json:"checked_at,omitzero"`
	SleepNS        int64     `json:"sleep_ns,omitempty"`
	PID            int       `json:"pid,omitempty"`
	UUID           string    `json:"uuid"`
	AdjustedAt     time.Time `json:"adjusted_at"`
	MonotonicNS    int64     `json:"monotonic_ns,omitempty"`
	Conflict       bool      `json:"conflict,omitempty"`
	RestorePending bool      `json:"restore_pending,omitempty"`
}

func pruneClockRecords(root string, removed []string, wholeDeployment bool) error {
	path := filepath.Join(root, "time-sync.json")
	if wholeDeployment {
		return removeOwnedRegularWithin(root, path)
	}
	records, err := readClockRecords(root)
	if err != nil || len(records) == 0 {
		return err
	}
	changed := false
	for _, name := range removed {
		if _, exists := records[name]; exists {
			delete(records, name)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if len(records) == 0 {
		return removeOwnedRegularWithin(root, path)
	}
	return fsutil.WriteJSONAtomic(path, records, 0o600)
}

func readClockRecords(root string) (map[string]clockRecord, error) {
	path := filepath.Join(root, "time-sync.json")
	records := make(map[string]clockRecord)
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Size() > 1<<20 {
			return nil, fmt.Errorf("time synchronization history is not a bounded regular file: %s", path)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		return records, nil
	} else {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read time synchronization history: %w", err)
	}
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, fmt.Errorf("read time synchronization history: %w", err)
	}
	if records == nil {
		records = make(map[string]clockRecord)
	}
	return records, nil
}

func (r clockRecord) due(node state.NodeState, now time.Time, slept time.Duration) bool {
	age := now.Sub(r.CheckedAt)
	return r.UUID != node.VMUUID || r.PID != node.Process.PID || r.RestorePending || age < 0 || age >= timejob.CheckInterval || (slept-time.Duration(r.SleepNS)).Abs() > time.Second
}

func (m Manager) Time(ctx context.Context, options timesync.Options) (TimeReport, error) {
	if !options.Startup || !options.Automatic || !options.Sync {
		return m.checkTime(ctx, options)
	}
	return m.checkBootClocks(ctx, options, Manager.checkTime)
}

// A detached startup check can run before either guest transport is ready,
// especially with --no-wait. Release all locks between attempts, reread the
// policy and skip guests another worker has already checked.
func (m Manager) checkBootClocks(ctx context.Context, options timesync.Options, check func(Manager, context.Context, timesync.Options) (TimeReport, error)) (TimeReport, error) {
	report, err := check(m, ctx, options)
	for _, delay := range []time.Duration{3 * time.Second, 6 * time.Second, 10 * time.Second} {
		partial := IsolatedPartial(err)
		if partial == nil {
			break
		}
		var waiting []string
		for _, row := range report.Nodes {
			if row.booting {
				waiting = append(waiting, row.Name)
			}
		}
		// Never hide a different failure or replay an uncertain write.
		if len(waiting) == 0 || len(waiting) != len(partial.Failures) {
			break
		}
		select {
		case <-ctx.Done():
			return report, errors.Join(err, ctx.Err())
		case <-time.After(delay):
		}
		m.Nodes = waiting
		options.IfDue = true
		report, err = check(m, ctx, options)
	}
	return report, err
}

func (m Manager) checkTime(ctx context.Context, options timesync.Options) (_ TimeReport, returnErr error) {
	report := TimeReport{Source: "host", Automatic: options.Automatic, Nodes: []TimeNode{}}
	deployment, err := m.openDeployment(false)
	if err != nil {
		return report, err
	}
	root := deployment.Root
	store := state.Store{Root: root}
	if _, err := store.ReadDeployment(); err != nil {
		if options.Automatic && errors.Is(err, os.ErrNotExist) {
			report.Message = "no deployment"
			return report, nil
		}
		return report, fmt.Errorf("read deployment for time synchronization: %w", err)
	}
	policy := timejob.Policy{Enabled: true}
	if options.Automatic {
		gate, err := timejob.LockPolicy(ctx, true)
		if err != nil {
			return report, err
		}
		defer func() { returnErr = lock.JoinRelease(returnErr, gate, "clock policy") }()
		policy, err = timejob.ReadPolicy()
		if err != nil {
			return report, err
		}
		if !policy.Enabled {
			report.Message = "automatic time synchronization disabled"
			return report, nil
		}
	}
	// Serialize only clock clients. A busy guest must never hold up ssh, exec,
	// lifecycle commands or work in another BARN_HOME.
	path := filepath.Join(root, "locks", "time.lock")
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return report, err
	}
	var worker, held *lock.File
	if options.Automatic {
		worker, err = backgroundClockLock(ctx, path, options.SkipBusy)
		if err == nil && worker == nil {
			report.Message = "skipped: another clock check is running"
			return report, nil
		}
	} else {
		worker, err = lock.Acquire(ctx, path, false)
	}
	if err != nil {
		return report, err
	}
	defer func() { returnErr = lock.JoinRelease(returnErr, worker, "clock worker") }()
	if options.Automatic {
		held, err = clockDeploymentLock(ctx, root, options.SkipBusy)
		if err == nil && held == nil {
			report.Message = "skipped: another barn command holds the deployment"
			return report, nil
		}
	} else {
		held, err = acquireDeploymentLock(ctx, root, false, m.Progress)
	}
	if err != nil {
		return report, err
	}
	defer func() {
		if held != nil {
			returnErr = lock.JoinRelease(returnErr, held, "time synchronization lock")
		}
	}()
	current, err := store.ReadDeployment()
	if err != nil {
		return report, err
	}
	names, err := selectedNodeNames(current.Resolved, m.Nodes)
	if err != nil {
		return report, err
	}
	records, err := readClockRecords(root)
	if err != nil {
		return report, err
	}
	batch := clockBatch{
		store: store, resolved: current.Resolved, records: records, options: options, report: &report,
		now: time.Now(), slept: timejob.SleepTime(),
	}
	active, err := batch.prepare(ctx, m, names, policy)
	if err != nil {
		return report, err
	}
	if options.Automatic {
		err = held.Release()
		held = nil
		if err != nil {
			return report, err
		}
	}
	partial := batch.run(ctx, m)
	if options.Automatic {
		if !active && partial == nil {
			return report, nil
		}
		// Never publish a result over a concurrent restore, restart or removal.
		held, err = clockDeploymentLock(ctx, root, options.SkipBusy)
		if err != nil {
			return report, err
		}
		if held == nil {
			report.Message = "skipped history: deployment busy"
			return report, partial
		}
		batch.records, err = readClockRecords(root)
		if err != nil {
			return report, err
		}
	}
	if options.Sync {
		if err := batch.save(); err != nil {
			return report, errors.Join(partial, err)
		}
	}
	if options.Automatic && report.Message == "" {
		result := TimeRun{TimeReport: report, At: time.Now().UTC()}
		if partial != nil {
			result.Error = "partial"
			result.Message = partial.Error()
		}
		if err := saveLastTimeRun(root, result); err != nil {
			return report, errors.Join(partial, err)
		}
	}
	return report, partial
}

// Preparation and publication run under the deployment lock. The network
// exchange uses only this snapshot and verifies each live process identity.
type clockBatch struct {
	store    state.Store
	resolved spec.Resolved
	nodes    []state.NodeState
	options  timesync.Options
	records  map[string]clockRecord
	report   *TimeReport
	now      time.Time
	slept    time.Duration
}

func (b *clockBatch) prepare(ctx context.Context, m Manager, names []string, policy timejob.Policy) (bool, error) {
	store := b.store
	root := store.Root
	var disabled []string
	if b.options.Automatic {
		var err error
		disabled, err = policy.Exceptions(root)
		if err != nil {
			return false, err
		}
	}
	// Settle stale processes. Live guests are verified below without the
	// deployment lock; do not probe their QMP sockets twice.
	var settle []string
	for _, name := range names {
		if slices.Contains(disabled, name) {
			continue
		}
		node, e := store.ReadNode(name)
		if e != nil {
			continue
		}
		switch node.Phase {
		case state.Running:
			if !process.Alive(node.Process.PID) {
				settle = append(settle, name)
			}
		case state.Starting, state.Stopping, state.Destroying:
			if !b.options.Automatic {
				settle = append(settle, name)
			}
		}
	}
	if len(settle) > 0 {
		settling := m
		settling.Nodes = settle
		var partial *PartialError
		if _, e := settling.statusForLocked(ctx, deploymentInfo{Root: root}, ""); e != nil && !errors.As(e, &partial) {
			return false, e
		}
	}
	b.nodes = make([]state.NodeState, len(names))
	b.report.Nodes = make([]TimeNode, len(names))
	active := false
	for i, name := range names {
		row := &b.report.Nodes[i]
		row.Name = name
		node, e := store.ReadNode(name)
		b.nodes[i] = node
		switch {
		case slices.Contains(disabled, name):
			row.Action = "disabled"
		case errors.Is(e, os.ErrNotExist):
			row.Action = "skipped-stopped"
		case e != nil:
			row.Action, row.Error = "failed", e.Error()
		case node.Phase == state.Stopped || node.Phase == state.Prepared || node.Phase == state.Absent:
			row.Action = "skipped-stopped"
		case node.Phase != state.Running:
			row.Action, row.Error = "failed", notRunningError(name).Error()
		case b.options.Automatic && b.options.IfDue && !b.records[name].due(node, b.now, b.slept):
			row.Action = "recent"
		default:
			hash, hashErr := spec.NodeHash(b.resolved, name)
			if hashErr != nil || hash != node.SpecHash {
				row.Action, row.Error = "failed", "applied node hash mismatch"
				continue
			}
			active = true
		}
	}
	return active, nil
}

func (b *clockBatch) run(ctx context.Context, m Manager) error {
	nodes := b.nodes
	runIndexedWorkers(len(nodes), m.concurrency(len(nodes)), func(i int) {
		row := &b.report.Nodes[i]
		if row.Action != "" {
			return
		}
		node := nodes[i]
		settings := b.options
		record := b.records[row.Name]
		if record.UUID == node.VMUUID {
			age := time.Since(record.AdjustedAt)
			settings.AfterRestore = record.RestorePending && b.options.Sync
			settings.RecentlyAdjusted = !record.AdjustedAt.IsZero() && age >= 0 && age < 10*time.Minute
			settings.LastAdjustedAt = record.AdjustedAt
			settings.LastMonotonicNS = record.MonotonicNS
			settings.LatchedConflict = record.Conflict
		}
		var e error
		row.Result, e = m.exchangeTime(ctx, deploymentInfo{Root: b.store.Root}, b.resolved.SSHUser, node, settings)
		if e != nil {
			row.booting = settings.Startup && retryClockConnection(row.Result, e)
			row.Error, row.Reason = e.Error(), failureReason(e)
			if row.Action == "" {
				row.Action = "failed"
			}
		}
	})
	failures := []NodeFailure{}
	for _, row := range b.report.Nodes {
		if row.Error != "" {
			failures = append(failures, NodeFailure{Node: row.Name, Stage: "time-sync", Error: row.Error, Reason: row.Reason})
		}
	}
	if len(failures) > 0 {
		return newPartialError(failures, len(nodes))
	}
	return nil
}

func (b *clockBatch) save() error {
	changed := false
	for i, row := range b.report.Nodes {
		node := b.nodes[i]
		if node.VMUUID == "" || node.Phase != state.Running || row.Action == "recent" || row.Action == "disabled" {
			continue
		}
		if b.report.Automatic {
			live, e := b.store.ReadNode(row.Name)
			if e != nil || live.VMUUID != node.VMUUID || live.Process != node.Process || live.Phase != state.Running {
				b.report.Message = "skipped history: VM changed during check"
				return nil
			}
		}
		updateClockRecord(b.records, node.VMUUID, row)
		record := b.records[row.Name]
		if record.UUID != node.VMUUID {
			record = clockRecord{UUID: node.VMUUID}
		}
		if row.Error == "" {
			record.CheckedAt, record.SleepNS, record.PID = b.now.UTC(), int64(b.slept), node.Process.PID
			record.Transport = row.Transport
			if row.After != nil {
				record.OffsetMS = row.After.OffsetMS
			} else if row.Before != nil {
				record.OffsetMS = row.Before.OffsetMS
			}
		} else {
			record.CheckedAt = time.Time{}
		}
		b.records[row.Name] = record
		changed = true
	}
	if changed {
		if err := fsutil.WriteJSONAtomic(filepath.Join(b.store.Root, "time-sync.json"), b.records, 0600); err != nil {
			return fmt.Errorf("save time synchronization history: %w", err)
		}
	}

	return nil
}

func (m Manager) exchangeTime(parent context.Context, deployment deploymentInfo, user string, node state.NodeState, options timesync.Options) (timesync.Result, error) {
	ctx, cancel := context.WithTimeout(parent, timesync.Timeout)
	defer cancel()
	lifecycle := vm.Lifecycle{Runner: m.runner(), QMP: &qmp.Client{Timeout: 2 * time.Second}, SSHUser: user}
	if err := lifecycle.ValidateIdentity(ctx, node.Runtime.QMP, node.Node, node.VMUUID); err != nil {
		return timesync.Result{}, fmt.Errorf("node %s QMP identity does not match: %w", node.Node, err)
	}
	if !process.MatchesLive(processIdentity(node.Process), node.Invocation) {
		return timesync.Result{}, fmt.Errorf("node %s recorded process identity does not match", node.Node)
	}
	expectedHash := node.GuestSpecHash
	if expectedHash == "" {
		expectedHash = node.SpecHash
	}
	expected := spec.ReadyMarker{Node: node.Node, Generation: node.Generation, SpecHash: expectedHash}
	if node.Invocation.HasTimeChannel() {
		result, e := timesync.RunVirtIO(ctx, qemu.TimeSocket(node.Runtime.QMP), expected, options)
		if !errors.Is(e, timesync.ErrUnavailable) || ctx.Err() != nil {
			return result, e
		}
	}
	// Legacy guests may not have the port until cold boot or the helper until
	// their next setup update. Only the fallback needs management SSH.
	sshPath, err := m.lookPath("ssh")
	if err != nil {
		return timesync.Result{}, err
	}
	privateKey, knownHosts, err := validateSSHArtifacts(deployment)
	if err != nil {
		return timesync.Result{}, err
	}
	args := openssh.SSHArgsForInstance(user, privateKey, knownHosts, openssh.HostKeyAlias(node.VMUUID), node.SSHPort)
	if args == nil {
		return timesync.Result{}, errors.New("invalid management SSH arguments")
	}
	result, err := timesync.Run(ctx, m.runner(), sshPath, args, expected, options)
	if options.Automatic && !options.Startup && retryClockConnection(result, err) && ctx.Err() == nil {
		select {
		case <-time.After(time.Second):
			return timesync.Run(ctx, m.runner(), sshPath, args, expected, options)
		case <-ctx.Done():
			return result, ctx.Err()
		}
	}
	return result, err
}

func retryClockConnection(result timesync.Result, err error) bool {
	var transport *execx.CommandError
	return result.Transport == "ssh" && result.Before == nil && errors.As(err, &transport) && transport.ExitCode == 255
}

// The restore marker is instance-specific. A failed RTC check must keep it
// pending even if the wall clock was adjusted. Keep the adjustment anchor as
// well, so an active NTP source cannot trigger a loop of automatic clock steps.
func updateClockRecord(records map[string]clockRecord, uuid string, row TimeNode) bool {
	if uuid == "" {
		return false
	}
	record := records[row.Name]
	if record.UUID != uuid {
		record = clockRecord{UUID: uuid}
	}
	switch row.Action {
	case "adjusted":
		next := clockRecord{UUID: uuid, AdjustedAt: time.Now().UTC(), RestorePending: record.RestorePending && row.Error != ""}
		if row.After != nil {
			if !row.After.HostTime.IsZero() {
				next.AdjustedAt = row.After.HostTime
			}
			next.MonotonicNS = row.After.MonotonicNS
		}
		records[row.Name] = next
	case "source-conflict":
		record.Conflict = true
		records[row.Name] = record
	case "within-threshold":
		if row.Error != "" || !record.Conflict && !record.RestorePending {
			return false
		}
		record.Conflict, record.RestorePending = false, false
		if record.AdjustedAt.IsZero() {
			delete(records, row.Name)
		} else {
			records[row.Name] = record
		}
	default:
		return false
	}
	return true
}

// TimeRun records one timestamped time status/sync report stored as time-last.json.
type TimeRun struct {
	TimeReport
	At    time.Time `json:"at"`
	Error string    `json:"error,omitempty"`
}

func saveLastTimeRun(root string, result TimeRun) error {
	return fsutil.WriteJSONAtomic(filepath.Join(root, "time-last.json"), result, 0600)
}

// ReadLastTimeRun loads the latest recorded automatic time check under root.
func ReadLastTimeRun(root string) (*TimeRun, error) {
	path := filepath.Join(root, "time-last.json")
	data, _, err := fsutil.ReadBoundedRegular(path, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read latest time check: %w", err)
	}
	var result TimeRun
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("read latest time check: %w", err)
	}
	return &result, nil
}

// ClockCheckDue is a lock-free hint for access commands. The worker repeats
// the decision with the current policy and process under the deployment lock.
func ClockCheckDue(root string, names []string) bool {
	records, err := readClockRecords(root)
	if err != nil || len(names) == 0 {
		return true
	}
	store := state.Store{Root: root}
	now, slept := time.Now(), timejob.SleepTime()
	for _, name := range names {
		node, err := store.ReadNode(name)
		if err == nil && node.Phase == state.Running && records[name].due(node, now, slept) {
			return true
		}
	}
	return false
}

// A periodic check must never initiate recovery of an interrupted snapshot
// or rebuild a deleted deployment. Only foreground lifecycle commands do that.
// A startup or re-enable worker can race the user's first foreground
// command. Give that worker a short grace period at both the read and
// commit boundaries. Periodic and on-access workers still skip busy roots.
func backgroundClockLock(ctx context.Context, path string, skipBusy bool) (*lock.File, error) {
	if skipBusy {
		held, err := lock.TryAcquire(path, false)
		if errors.Is(err, lock.ErrBusy) {
			return nil, nil
		}
		return held, err
	}
	wait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	held, err := lock.Acquire(wait, path, false)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return nil, nil
	}
	return held, err
}

func clockDeploymentLock(ctx context.Context, root string, skipBusy bool) (*lock.File, error) {
	held, err := backgroundClockLock(ctx, deploymentLockPath(root), skipBusy)
	if err != nil || held == nil {
		return nil, err
	}
	if e := checkSnapshotPending(root); e != nil {
		return nil, lock.JoinRelease(e, held, "clock snapshot check")
	}
	return held, nil
}

// ClockStatus reports the effective policy and the last successful sync per
// instance. A check of a single node must not hide the rest of the deployment.
type ClockStatus struct {
	Name           string    `json:"name"`
	Enabled        bool      `json:"enabled"`
	Transport      string    `json:"transport,omitempty"`
	OffsetMS       float64   `json:"offset_ms,omitempty"`
	CheckedAt      time.Time `json:"checked_at,omitzero"`
	RestorePending bool      `json:"restore_pending,omitempty"`
}

func ReadClockStatus(root string, policy timejob.Policy) ([]ClockStatus, error) {
	store := state.Store{Root: root}
	current, err := store.ReadDeployment()
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	records, err := readClockRecords(root)
	if err != nil {
		return nil, err
	}
	disabled, err := policy.Exceptions(root)
	if err != nil {
		return nil, err
	}
	rows := make([]ClockStatus, 0, len(current.Resolved.Nodes))
	for _, n := range current.Resolved.Nodes {
		row := ClockStatus{Name: n.Name, Enabled: policy.Enabled && !slices.Contains(disabled, n.Name)}
		if record, ok := records[n.Name]; ok {
			if node, e := store.ReadNode(n.Name); e == nil && node.VMUUID == record.UUID {
				row.CheckedAt, row.RestorePending = record.CheckedAt, record.RestorePending
				if !record.CheckedAt.IsZero() {
					row.Transport, row.OffsetMS = record.Transport, record.OffsetMS
				}
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}
