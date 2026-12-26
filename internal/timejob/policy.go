package timejob

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/lock"
	"github.com/pgsty/barn/internal/platform"
	"github.com/pgsty/barn/internal/state"
	"golang.org/x/sys/unix"
)

const CheckInterval = 5 * time.Minute

type Policy state.ClockPolicy

func (p Policy) Allows(root, name string) bool {
	names, err := p.Exceptions(root)
	return err == nil && p.Enabled && !slices.Contains(names, name)
}

func (p Policy) Exceptions(root string) ([]string, error) {
	id, err := platform.HomeID(root, false)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if names, ok := p.Disabled[id]; ok {
		return names, nil
	}
	// Unregistered legacy entries are valid only at their exact location.
	path, err := fsutil.CanonicalPath(root)
	return p.Disabled[path], err
}

func ReadPolicy() (Policy, error) {
	reg, err := state.DefaultHomeRegistry()
	if err != nil {
		return Policy{}, err
	}
	p, err := reg.ReadClockPolicy()
	return Policy(p), err
}

// A successful disable is a barrier. Every automatic worker has to acquire
// the shared side before reading policy and keep it through the final reply.
func LockPolicy(ctx context.Context, shared bool) (*lock.File, error) {
	reg, err := state.DefaultHomeRegistry()
	if err != nil {
		return nil, err
	}
	return reg.LockClockPolicy(ctx, shared)
}

func SetPolicy(ctx context.Context, root string, nodes []string, enabled bool) (_ Policy, returnErr error) {
	held, err := LockPolicy(ctx, false)
	if err != nil {
		return Policy{}, err
	}
	defer func() { returnErr = lock.JoinRelease(returnErr, held, "clock policy") }()
	p, err := ReadPolicy()
	if err != nil {
		return Policy{}, err
	}
	if len(nodes) == 0 {
		p.Enabled = enabled
	} else {
		root, err = fsutil.CanonicalPath(root)
		if err != nil {
			return Policy{}, err
		}
		id, err := platform.HomeID(root, true)
		if err != nil {
			return Policy{}, err
		}
		if p.Disabled == nil {
			p.Disabled = make(map[string][]string)
		}
		names := append(p.Disabled[id], p.Disabled[root]...)
		delete(p.Disabled, root)
		for _, name := range nodes {
			if i := slices.Index(names, name); i >= 0 {
				if enabled {
					names = slices.Delete(names, i, i+1)
				}
			} else if !enabled {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		if len(names) == 0 {
			delete(p.Disabled, id)
		} else {
			p.Disabled[id] = names
		}
	}
	return p, fsutil.WriteJSONAtomic(filepath.Join(filepath.Dir(held.Path()), "time.json"), p, 0600)
}

// SleepTime is cumulative host suspension. Subtracting two clocks in the
// same rate domain avoids counting a wall-clock correction as laptop sleep.
func SleepTime() time.Duration {
	var continuous, awake unix.Timespec
	if unix.ClockGettime(continuousClock, &continuous) != nil || unix.ClockGettime(awakeClock, &awake) != nil {
		return 0
	}
	return time.Duration(continuous.Nano() - awake.Nano())
}
