package timejob

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/lock"
	"github.com/pgsty/barn/internal/state"
	"golang.org/x/sys/unix"
)

const CheckInterval = 5 * time.Minute

// Preferences live outside the deployment and snapshot stores. Node exceptions
// are scoped by canonical BARN_HOME, even when several labs use the same names.
type Policy struct {
	Enabled  bool                `json:"enabled"`
	Disabled map[string][]string `json:"disabled_nodes,omitempty"`
}

func (p Policy) Allows(root, name string) bool {
	return p.Enabled && !slices.Contains(p.Exceptions(root), name)
}

func (p Policy) Exceptions(root string) []string {
	if len(p.Disabled) == 0 {
		return nil
	}
	if resolved, err := fsutil.CanonicalPath(root); err == nil {
		root = resolved
	}
	return p.Disabled[root]
}

func ReadPolicy() (Policy, error) {
	reg, err := state.DefaultHomeRegistry()
	if err != nil {
		return Policy{}, err
	}
	data, _, err := fsutil.ReadBoundedRegular(filepath.Join(reg.Dir, "time.json"), 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return Policy{Enabled: true}, nil
	}
	if err != nil {
		return Policy{}, err
	}
	var p Policy
	if err = json.Unmarshal(data, &p); err != nil {
		return Policy{}, fmt.Errorf("read clock policy: %w", err)
	}
	return p, nil
}

// A successful disable is a barrier. Every automatic worker has to acquire
// the shared side before reading policy and keep it through the final reply.
func LockPolicy(ctx context.Context, shared bool) (*lock.File, error) {
	reg, err := state.DefaultHomeRegistry()
	if err != nil {
		return nil, err
	}
	if err = fsutil.EnsurePrivateDir(reg.Dir, 0700); err != nil {
		return nil, err
	}
	return lock.Acquire(ctx, filepath.Join(reg.Dir, "time.lock"), shared)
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
		if p.Disabled == nil {
			p.Disabled = make(map[string][]string)
		}
		names := p.Disabled[root]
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
			delete(p.Disabled, root)
		} else {
			p.Disabled[root] = names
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
