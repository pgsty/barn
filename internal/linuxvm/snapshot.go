package linuxvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/lock"
	"github.com/pgsty/barn/internal/naming"
	"github.com/pgsty/barn/internal/qmp"
	"github.com/pgsty/barn/internal/snapshot"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
)

type SnapshotOptions struct {
	Action            string
	Name              string
	DryRun            bool
	All               bool
	RestorePersistent bool
	ExpectPlan        string
}

type SnapshotCheck struct {
	ID    string `json:"id"`
	Name  string `json:"name,omitempty"`
	Valid bool   `json:"valid"`
	Error string `json:"error,omitempty"`
	Bytes int64  `json:"file_bytes,omitempty"`
}

type SnapshotResult struct {
	Checks      []SnapshotCheck `json:"checks,omitempty"`
	Quarantined string          `json:"quarantined_path,omitempty"`
	snapshot.Manifest
	Action         string              `json:"action"`
	DryRun         bool                `json:"dry_run"`
	PlanHash       string              `json:"plan_hash,omitempty"`
	OperationID    string              `json:"operation_id,omitempty"`
	RequiredBytes  int64               `json:"estimated_copy_bytes"`
	ReserveBytes   int64               `json:"reserve_bytes,omitempty"`
	AvailableBytes uint64              `json:"available_bytes"`
	Blockers       []string            `json:"blockers"`
	Snapshots      []snapshot.Manifest `json:"snapshots,omitempty"`
}

// Snapshot reads only the committed deployment. Both locks are released
// before the CLI waits for confirmation. ExpectPlan binds a later write.
func (m Manager) Snapshot(ctx context.Context, o SnapshotOptions) (out SnapshotResult, retErr error) {
	out.Action, out.DryRun, out.OperationID = o.Action, o.DryRun, m.OperationID
	out.Blockers = []string{}
	if o.All && o.Action != "verify" || o.Action == "verify" && o.All == (o.Name != "") {
		return out, failure.New(failure.Usage, errors.New("specify one snapshot name or --all for verify"))
	}
	if o.Action == "quarantine" && !identity.ValidUUID(o.Name) {
		return out, failure.New(failure.Usage, errors.New("quarantine requires the snapshot UUID from snapshot verify --all"))
	}
	if o.Action != "list" && !o.All && o.Action != "quarantine" && !naming.ValidNodeName(o.Name) {
		return out, failure.New(failure.Usage, errors.New("snapshot name must be 1-63 lowercase letters, digits or hyphens, starting and ending with a letter or digit"))
	}
	if o.Action != "save" && len(m.Nodes) > 0 {
		return out, failure.New(failure.Usage, errors.New("only snapshot save accepts a node selection"))
	}
	deployment, err := m.openDeployment(false)
	if err != nil {
		return out, err
	}
	s := snapshot.Store{Root: deployment.Root}
	read := o.DryRun || o.Action == "list" || o.Action == "show" || o.Action == "verify"
	if read {
		// Never create a Barn home or its locks for an empty read-only preview.
		for _, path := range []string{state.AllocatorLockPath(s.Root), deploymentLockPath(s.Root)} {
			if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
				if _, missing := os.Lstat(s.Dir()); errors.Is(missing, os.ErrNotExist) {
					if o.Action == "list" || o.Action == "verify" && o.All {
						out.Snapshots = []snapshot.Manifest{}
						return out, nil
					}
					return out, snapshotConflict("no applied deployment or snapshots in %s", s.Root)
				}
				return out, fmt.Errorf("missing deployment lock %s", path)
			} else if err != nil {
				return out, err
			}
		}
	}
	if out.OperationID == "" {
		out.OperationID, err = identity.NewUUID()
		if err != nil {
			return out, err
		}
	}
	defer func() {
		if retErr != nil {
			out.Blockers = append(out.Blockers, retErr.Error())
			retErr = failure.Fallback(failure.Integrity, retErr)
		}
	}()
	allocator, err := waitForLock(ctx, state.AllocatorLockPath(s.Root), read, m.Progress)
	if err != nil {
		return out, err
	}
	defer func() { retErr = lock.JoinRelease(retErr, allocator, "snapshot reference lock") }()
	held, err := acquireDeploymentLock(ctx, s.Root, read, m.Progress)
	if err != nil {
		return out, err
	}
	defer func() { retErr = lock.JoinRelease(retErr, held, "snapshot deployment lock") }()
	if err := s.CheckLayout(); err != nil {
		return out, err
	}
	if o.Action == "list" || o.Action == "save" {
		all, err := s.List()
		if err == nil {
			err = verifySnapshotHome(s.Root, all)
		}
		if o.Action == "list" {
			out.Snapshots = all
			return out, err
		}
		if err != nil {
			return out, err
		}
		for _, item := range all {
			if item.Name == o.Name {
				return out, snapshotConflict("snapshot %s already exists", o.Name)
			}
		}
	} else {
		entries, err := s.Scan()
		if err != nil {
			return out, err
		}
		if o.Action == "verify" {
			err = m.verifySnapshots(ctx, s, entries, o, &out)
			return out, err
		}
		for _, entry := range entries {
			if o.Action == "quarantine" {
				if entry.ID != o.Name {
					continue
				}
				out.ID, out.Name = entry.ID, entry.Manifest.Name
				out.Quarantined, out.PlanHash, err = s.Quarantine(ctx, entry, o.DryRun, o.ExpectPlan)
				return out, err
			}
			if entry.Manifest.Name != o.Name {
				continue
			}
			if entry.Err != nil {
				return out, fmt.Errorf("snapshot %s: %w", entry.ID, entry.Err)
			}
			out.Manifest = entry.Manifest
			if err := verifySnapshotHome(s.Root, []snapshot.Manifest{out.Manifest}); err != nil {
				return out, err
			}
			break
		}
		if out.ID == "" {
			return out, snapshotConflict("snapshot %s does not exist", o.Name)
		}
	}
	var plan snapshotPlan
	switch o.Action {
	case "save":
		out.Name = o.Name
		out.ID, err = identity.NewUUID()
		if err != nil {
			return out, err
		}
		plan, err = m.planSnapshot(ctx, s, &out, nil, false)
	case "show", "restore", "delete":
		if o.Action != "delete" {
			plan, err = m.planSnapshot(ctx, s, &out, &out.Manifest, o.Action == "show")
			if o.Action == "show" {
				if err != nil {
					out.Blockers = append(out.Blockers, err.Error())
				}
				return out, nil
			}
		}
	default:
		return out, failure.New(failure.Usage, errors.New("unknown snapshot operation"))
	}
	if err != nil {
		return out, err
	}
	if o.Action != "delete" {
		out.AvailableBytes, _, err = fsutil.AvailableBytes(s.Dir())
		if err != nil {
			return out, err
		}
		// Allow room for the journals and guest writes during a live copy.
		// This is an estimate, not a reservation by the filesystem.
		out.ReserveBytes = 8 << 20
		for _, node := range plan.runtime {
			if node.Phase == state.Running {
				out.ReserveBytes += 64 << 20
			}
		}
		if out.RequiredBytes < 0 || uint64(out.RequiredBytes)+uint64(out.ReserveBytes) > out.AvailableBytes {
			return out, failure.New(failure.Resource, fmt.Errorf("insufficient space for snapshot, need %d bytes plus %d bytes of headroom, available %d", out.RequiredBytes, out.ReserveBytes, out.AvailableBytes))
		}
	}
	if o.Action != "save" {
		manifestPath := filepath.Join(s.Saved(out.ID), "manifest.json")
		manifestStamp, err := snapshot.Stat(manifestPath)
		if err != nil {
			return out, err
		}
		digest, err := snapshot.Digest(ctx, manifestPath)
		if err != nil {
			return out, err
		}
		stamps := append([]snapshot.Stamp{manifestStamp}, plan.stamps...)
		for _, f := range out.Files {
			st, e := snapshot.Stat(filepath.Join(s.Saved(out.ID), f.Relative()))
			if e != nil {
				return out, e
			}
			stamps = append(stamps, st)
			if o.Action == "restore" && f.Persistent && f.Path != f.Relative() {
				marker, err := snapshot.Stat(filepath.Join(s.Root, filepath.Dir(f.Path), "ownership.json"))
				if err != nil {
					return out, err
				}
				stamps = append(stamps, marker)
			}
		}
		out.PlanHash, err = snapshotPlanHash(o.Action, digest, out.Manifest, stamps)
		if err != nil {
			return out, err
		}
		if o.ExpectPlan != "" && o.ExpectPlan != out.PlanHash {
			return out, snapshotConflict("snapshot or targets changed since preview, review the scope again")
		}
	}
	if read {
		return out, nil
	}
	if o.Action == "delete" {
		return out, s.Delete(out.Manifest)
	}
	if o.Action == "restore" && out.Persistent > 0 && !o.RestorePersistent {
		return out, snapshotConflict("snapshot includes %d persistent disk(s), use --restore-persistent to overwrite them", out.Persistent)
	}
	in := snapshot.Intent{Action: o.Action, Operation: out.OperationID, Snapshot: out.Manifest}
	if err := s.Begin(in); err != nil {
		return out, errors.Join(err, recoverSnapshots(context.WithoutCancel(ctx), s.Root))
	}
	defer func() {
		if e := recoverSnapshots(context.WithoutCancel(ctx), s.Root); e != nil {
			retErr = errors.Join(retErr, e)
		}
	}()
	if o.Action == "restore" {
		m.report("snapshot", "Staging verified replacement disks")
		err = s.Restore(ctx, out.Manifest, plan.stamps)
		return out, err
	}
	err = plan.capture(ctx, m, &out)
	return out, err
}

func (p snapshotPlan) backups(operation string, m snapshot.Manifest, n snapshot.Node) []qmp.Backup {
	var disks []qmp.Backup
	for i, f := range m.Files {
		if n.Name != f.Node || f.Role == "seed" {
			continue
		}
		format := "qcow2"
		if f.Role == "nvram" {
			format = "raw"
		}
		id := fmt.Sprintf("bs-%.16s-%d", strings.ReplaceAll(operation, "-", ""), i)
		disks = append(disks, qmp.Backup{ID: id, Source: p.sources[f.Path], Target: filepath.Join(p.Stage(), f.Relative()), Format: format, Top: f.Role == "root"})
	}
	return disks
}

func (p snapshotPlan) capture(ctx context.Context, m Manager, out *SnapshotResult) error {
	out.Created = time.Now().UTC()
	live := map[string][]qmp.Backup{}
	for i := range out.Nodes {
		n := &out.Nodes[i]
		if n.Mode == "live" {
			live[n.Name] = p.backups(out.OperationID, out.Manifest, *n)
		}
		n.Start = out.Created
	}
	for _, f := range out.Files {
		dest := filepath.Join(p.Stage(), f.Relative())
		var err error
		switch {
		case live[f.Node] == nil || f.Role == "seed":
			err = snapshot.Copy(ctx, filepath.Join(p.Root, f.Path), dest)
		case f.Role == "root":
			_, err = p.disks.CreateOverlay(ctx, verifiedBase(out.Nodes, f.Node), dest, f.Size)
		case f.Role == "data":
			_, err = p.disks.CreateBlank(ctx, dest, f.Size)
		case f.Role == "nvram":
			var file *os.File
			file, err = os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err == nil {
				err = errors.Join(file.Truncate(f.Size), file.Close())
			}
		}
		if err != nil {
			return err
		}
	}
	// Guest setup may have returned just before save. Its ready marker can
	// still be entirely in guest cache, invisible to QEMU's block layer.
	if len(live) != 0 {
		m.report("snapshot", "Flushing and checking guest readiness over SSH")
		for _, n := range out.Nodes {
			if n.Mode == "live" {
				if err := p.syncReady(ctx, m, p.runtime[n.Name]); err != nil {
					return err
				}
			}
		}
	}
	for name, disks := range live {
		if err := backupClient().AttachBackups(ctx, p.runtime[name].Runtime.QMP, disks); err != nil {
			return fmt.Errorf("attach targets for %s: %w", name, err)
		}
	}
	// Stage every target before entering the short cross-machine capture window.
	errs := make([]error, len(out.Nodes))
	runIndexedWorkers(len(out.Nodes), len(out.Nodes), func(i int) {
		n := &out.Nodes[i]
		if disks := live[n.Name]; disks != nil {
			n.Start = time.Now().UTC()
			errs[i] = backupClient().StartBackups(ctx, p.runtime[n.Name].Runtime.QMP, disks)
		}
		n.End = time.Now().UTC()
	})
	if err := errors.Join(errs...); err != nil {
		return err
	}
	m.report("snapshot", "Capture points established, application writes may resume while disks copy")
	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	runIndexedWorkers(len(out.Nodes), len(out.Nodes), func(i int) {
		name := out.Nodes[i].Name
		if disks := live[name]; disks != nil {
			socket := p.runtime[name].Runtime.QMP
			c := backupClient()
			if err := c.WaitBackups(wait, socket, disks, false); err != nil {
				errs[i] = fmt.Errorf("copy %s: %w", name, err)
				cancel()
				return
			}
			errs[i] = c.CleanupBackups(ctx, socket, disks)
		}
	})
	if err := errors.Join(errs...); err != nil {
		return err
	}
	m.report("snapshot", "Verifying disks and checksums")
	for i := range out.Files {
		f := &out.Files[i]
		target := filepath.Join(p.Stage(), f.Relative())
		if err := snapshot.Sync(target); err != nil {
			return err
		}
		if err := p.verifyOffline(ctx, target, *f, verifiedBase(out.Nodes, f.Node)); err != nil {
			return err
		}
		stamp, err := snapshot.Stat(target)
		if err != nil {
			return err
		}
		f.Bytes = stamp.Length
		f.Digest, err = snapshot.Digest(ctx, target)
		if err != nil {
			return err
		}
		if live[f.Node] == nil || f.Role == "seed" {
			source := filepath.Join(p.Root, f.Path)
			digest, err := snapshot.Digest(ctx, source)
			if err != nil {
				return err
			}
			if digest != f.Digest {
				return fmt.Errorf("snapshot copy mismatch: %s", f.Path)
			}
		}
		out.Bytes += f.Bytes
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.Publish(out.Manifest)
}

func recoverSnapshots(ctx context.Context, root string) error {
	s := snapshot.Store{Root: root}
	store := state.Store{Root: root}
	guard := func(in snapshot.Intent) error {
		if err := verifySnapshotHome(root, []snapshot.Manifest{in.Snapshot}); err != nil {
			return err
		}
		procs, err := currentHomeProcesses(root, GlobalDiscoverOptions{})
		if err != nil {
			return err
		}
		applied, err := store.ReadDeployment()
		if err != nil {
			return err
		}
		for _, n := range in.Snapshot.Nodes {
			node, err := store.ReadNode(n.Name)
			if err != nil {
				return err
			}
			current := snapshot.Node{Guest: node.GuestSpecHash}
			current.Spec, err = spec.NodeHash(applied.Resolved, n.Name)
			if err != nil {
				return err
			}
			current.Compatibility, err = snapshotSpecHash(applied.Resolved, n.Name)
			if err != nil {
				return err
			}
			if node.VMUUID != n.UUID || !n.Created.Equal(node.CreatedAt) || node.Generation != n.Generation || node.SpecHash != current.Spec || !sameSnapshotSpec(n, current) {
				return errors.New("snapshot recovery target changed")
			}
			if in.Action == "restore" {
				if err := snapshotRuntime(ctx, node, procs, true); err != nil {
					return err
				}
				continue
			}
			if n.Mode != "live" {
				continue
			}
			obs, err := runtimeIdentityAuditor(2*time.Second)(ctx, node)
			if err != nil {
				return err
			}
			if !obs.Live {
				for _, proc := range procs {
					if proc.Node == n.Name {
						return fmt.Errorf("cannot prove backup files released by %s", n.Name)
					}
				}
				continue
			}
			if err := snapshotRuntime(ctx, node, procs, false); err != nil {
				return err
			}
			disks := (snapshotPlan{Store: s}).backups(in.Operation, in.Snapshot, n)
			bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
			err = backupClient().CleanupBackups(bounded, node.Runtime.QMP, disks)
			cancel()
			if err != nil {
				return fmt.Errorf("snapshot cleanup pending for %s: %w", n.Name, err)
			}
		}
		return nil
	}
	finish := func(in snapshot.Intent) error {
		if err := prepareRestoreMetadata(s, in.Snapshot, in.Operation); err != nil {
			return err
		}
		records, err := readClockRecords(root)
		if err != nil {
			return err
		}
		var names []string
		for _, n := range in.Snapshot.Nodes {
			node, err := store.ReadNode(n.Name)
			if err != nil {
				return err
			}
			if err := store.WriteGuestWarnings(node, nil); err != nil {
				return err
			}
			// The previous guest's monotonic timeline and NTP conflicts
			// no longer apply. Replaying the commit resets the same marker.
			records[n.Name] = clockRecord{UUID: node.VMUUID, RestorePending: true}
			names = append(names, n.Name)
		}
		if err := fsutil.WriteJSONAtomic(filepath.Join(root, "time-sync.json"), records, 0600); err != nil {
			return err
		}
		last, err := ReadLastTimeRun(root)
		if err != nil || last == nil {
			return err
		}
		last.Nodes = slices.DeleteFunc(last.Nodes, func(n TimeNode) bool { return slices.Contains(names, n.Name) })
		path := filepath.Join(root, "time-last.json")
		if len(last.Nodes) == 0 {
			return removeOwnedRegularWithin(root, path)
		}
		return fsutil.WriteJSONAtomic(path, last, 0600)
	}
	return s.Recover(guard, finish)
}

// Auxiliary reports are disposable, but an unsafe path must block a restore
// before any disk switch. A corrupt regular file is preserved on commit.
// An empty operation means preflight, which never writes or renames anything.
func prepareRestoreMetadata(s snapshot.Store, saved snapshot.Manifest, operation string) error {
	for _, n := range saved.Nodes {
		path := filepath.Join(s.Root, "guest-warnings", n.Name+".json")
		if err := s.CheckPath(path); err != nil {
			return err
		}
		if _, err := snapshot.Stat(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	for _, name := range []string{"time-sync.json", "time-last.json"} {
		path := filepath.Join(s.Root, name)
		st, err := snapshot.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if st.Length <= 1<<20 {
			data, _, err := fsutil.ReadBoundedRegular(path, 1<<20)
			if err != nil {
				return err
			}
			var target any = &TimeRun{}
			if name == "time-sync.json" {
				target = &map[string]clockRecord{}
			}
			if json.Unmarshal(data, target) == nil {
				continue
			}
		}
		if operation == "" {
			continue
		}
		backup := path + ".invalid-" + operation
		if _, err := os.Lstat(backup); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("cannot preserve invalid time history at %s", backup)
		}
		if err := os.Rename(path, backup); err != nil {
			return err
		}
		if err := fsutil.SyncDir(s.Root); err != nil {
			return err
		}
	}
	return nil
}

func (m Manager) verifySnapshots(ctx context.Context, s snapshot.Store, entries []snapshot.Entry, opts SnapshotOptions, out *SnapshotResult) error {
	out.Checks = []SnapshotCheck{}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		saved := entry.Manifest
		if !opts.All && saved.Name != opts.Name {
			continue
		}
		row := SnapshotCheck{ID: entry.ID, Name: saved.Name}
		err := entry.Err
		if err == nil {
			row.Bytes = saved.Bytes
			err = verifySnapshotHome(s.Root, []snapshot.Manifest{saved})
		}
		if err == nil {
			m.report("snapshot", "Verifying snapshot "+saved.Name)
			result := SnapshotResult{Manifest: saved, Action: "verify"}
			_, err = m.planSnapshot(ctx, s, &result, &saved, false)
		}
		row.Valid = err == nil
		if err != nil {
			row.Error = err.Error()
		}
		out.Checks = append(out.Checks, row)
	}
	if !opts.All && len(out.Checks) == 0 {
		return snapshotConflict("snapshot %s does not exist", opts.Name)
	}
	bad := 0
	for _, check := range out.Checks {
		if !check.Valid {
			bad++
		}
	}
	if bad > 0 {
		return fmt.Errorf("%d of %d snapshots failed verification", bad, len(out.Checks))
	}
	return nil
}
