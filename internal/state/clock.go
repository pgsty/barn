package state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/lock"
)

// ClockPolicy stores per-node exceptions by home ID. Older versions used paths.
type ClockPolicy struct {
	Enabled  bool                `json:"enabled"`
	Disabled map[string][]string `json:"disabled_nodes,omitempty"`
}

func (r HomeRegistry) LockClockPolicy(ctx context.Context, shared bool) (*lock.File, error) {
	if err := r.ensureDir(); err != nil {
		return nil, err
	}
	return lock.Acquire(ctx, filepath.Join(r.Dir, "time.lock"), shared)
}

func (r HomeRegistry) ReadClockPolicy() (ClockPolicy, error) {
	p, _, err := r.readClockPolicy()
	return p, err
}

// Only the saved record establishes who owned an old path. Reading a policy
// never writes it or follows the current target of a replaced home link.
func (r HomeRegistry) readClockPolicy() (ClockPolicy, bool, error) {
	data, _, err := fsutil.ReadBoundedRegular(filepath.Join(r.Dir, "time.json"), 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return ClockPolicy{Enabled: true}, false, nil
	}
	if err != nil {
		return ClockPolicy{}, false, err
	}
	var p ClockPolicy
	if err := json.Unmarshal(data, &p); err != nil {
		return ClockPolicy{}, false, fmt.Errorf("read clock policy: %w", err)
	}
	for key := range p.Disabled {
		if filepath.IsAbs(key) {
			records, err := r.Records()
			if err != nil {
				return ClockPolicy{}, false, err
			}
			return p, p.migratePaths(records), nil
		}
	}
	return p, false, nil
}

func (p ClockPolicy) migratePaths(records []HomeRecord) bool {
	changed := false
	for _, record := range records {
		if record.RootID == "" {
			continue
		}
		path := record.Root
		if _, ok := p.Disabled[path]; !ok {
			// A ledger may spell a parent as /var instead of /private/var.
			if matches, _ := record.MatchesDirectory(); !matches {
				continue
			}
			path, _ = fsutil.ResolveParent(path)
		}
		if old, ok := p.Disabled[path]; ok {
			names := append(p.Disabled[record.RootID], old...)
			slices.Sort(names)
			p.Disabled[record.RootID] = slices.Compact(names)
			delete(p.Disabled, path)
			changed = true
		}
	}
	return changed
}

// Call under homes.lock before forgetting an old path. Take time.lock only for
// a real migration and re-read after any concurrent policy update.
func (r HomeRegistry) preserveClockPolicy(ctx context.Context) (returnErr error) {
	if _, changed, err := r.readClockPolicy(); err != nil || !changed {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, homeRegistryWait)
	defer cancel()
	held, err := r.LockClockPolicy(ctx, false)
	if err != nil {
		return err
	}
	defer func() { returnErr = lock.JoinRelease(returnErr, held, "clock policy") }()
	p, changed, err := r.readClockPolicy()
	if err != nil || !changed {
		return err
	}
	return fsutil.WriteJSONAtomic(filepath.Join(r.Dir, "time.json"), p, 0600)
}
