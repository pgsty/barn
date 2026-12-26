package state

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/lock"
	"github.com/pgsty/barn/internal/platform"
)

const (
	HomeRegistrySchema = 1
	homeRegistryWait   = 2 * time.Second
)

// HomeRecord is one soft-registry hint naming a BARN_HOME where this Unix user
// created or updated a Linux deployment. Callers always re-verify the directory
// on disk; missing or empty roots are pruned lazily.
type HomeRecord struct {
	Root        string    `json:"root"`
	RootID      string    `json:"root_id,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
	LastCommand string    `json:"last_command,omitempty"`
	LastSource  string    `json:"last_source,omitempty"`
}

type homeRegistryDocument struct {
	Schema int          `json:"schema"`
	Homes  []HomeRecord `json:"homes"`
}

// HomeRegistry manages the per-user known BARN_HOME ledger outside BARN_HOME.
type HomeRegistry struct {
	Dir string
}

// DefaultHomeRegistry resolves ${XDG_CONFIG_HOME:-~/.config}/barn without
// creating any directory on disk.
func DefaultHomeRegistry() (HomeRegistry, error) {
	configHome := os.Getenv("XDG_CONFIG_HOME")
	if configHome == "" {
		home, err := platform.AccountHomeDir()
		if err != nil {
			return HomeRegistry{}, err
		}
		if !filepath.IsAbs(home) {
			return HomeRegistry{}, errors.New("user home directory must be absolute")
		}
		configHome = home + "/.config"
	} else if !filepath.IsAbs(configHome) {
		return HomeRegistry{}, errors.New("XDG_CONFIG_HOME must be an absolute path")
	}
	dir, err := fsutil.CanonicalPath(configHome + "/barn")
	return HomeRegistry{Dir: dir}, err
}

func (r HomeRegistry) filePath() string { return filepath.Join(r.Dir, "homes.json") }
func (r HomeRegistry) lockPath() string { return filepath.Join(r.Dir, "homes.lock") }

func (r HomeRegistry) ensureDir() error {
	if r.Dir == "" || !filepath.IsAbs(r.Dir) {
		return errors.New("home registry directory must be absolute")
	}
	if err := os.MkdirAll(filepath.Dir(r.Dir), 0o700); err != nil {
		return err
	}
	return fsutil.EnsurePrivateDir(r.Dir, 0o700)
}

func (r HomeRegistry) acquireLock(ctx context.Context) (*lock.File, error) {
	if err := r.ensureDir(); err != nil {
		return nil, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, homeRegistryWait)
	defer cancel()
	return lock.Acquire(waitCtx, r.lockPath(), false)
}

func validateHomeRegistry(doc homeRegistryDocument) error {
	if doc.Schema != HomeRegistrySchema {
		return fmt.Errorf("unsupported home registry schema %d", doc.Schema)
	}
	seen := make(map[string]struct{}, len(doc.Homes))
	for _, record := range doc.Homes {
		if record.Root == "" || !filepath.IsAbs(record.Root) || strings.ContainsAny(record.Root, "\x00\r\n") || record.UpdatedAt.IsZero() {
			return errors.New("home registry record is invalid")
		}
		if _, duplicate := seen[record.Root]; duplicate {
			return fmt.Errorf("duplicate home registry root %s", record.Root)
		}
		seen[record.Root] = struct{}{}
	}
	return nil
}

func (r HomeRegistry) readUnlocked() (homeRegistryDocument, bool, error) {
	var doc homeRegistryDocument
	err := strictRead(r.filePath(), &doc)
	if errors.Is(err, os.ErrNotExist) {
		return homeRegistryDocument{Schema: HomeRegistrySchema}, false, nil
	}
	if err != nil {
		return homeRegistryDocument{}, false, err
	}
	if err := validateHomeRegistry(doc); err != nil {
		return homeRegistryDocument{}, false, err
	}
	return doc, true, nil
}

func (r HomeRegistry) writeUnlocked(records []HomeRecord) error {
	sorted := append([]HomeRecord(nil), records...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Root < sorted[j].Root })
	doc := homeRegistryDocument{Schema: HomeRegistrySchema, Homes: sorted}
	if sorted == nil {
		doc.Homes = []HomeRecord{}
	}
	if err := validateHomeRegistry(doc); err != nil {
		return err
	}
	return writeJSON(r.filePath(), doc)
}

// HomeID reads the private marker that follows a home across renames.
// Only explicit writes may create a missing marker.
func HomeID(root string, create bool) (string, error) {
	path := filepath.Join(root, ".barn-home-id")
	data, _, err := fsutil.ReadBoundedRegular(path, 64)
	if errors.Is(err, os.ErrNotExist) && create {
		id, err := identity.NewUUID()
		if err != nil {
			return "", err
		}
		if err = fsutil.AtomicCreate(path, []byte(id), 0600); err == nil {
			return id, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		return HomeID(root, false)
	}
	if err != nil {
		return "", err
	}
	if !identity.ValidUUID(string(data)) {
		return "", fmt.Errorf("invalid Barn home identity in %s", path)
	}
	return string(data), nil
}

func (r HomeRecord) MatchesDirectory() (bool, error) {
	id, err := HomeID(r.Root, false)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return id == r.RootID, err
}

// Register refreshes the canonical home and drops older aliases for it.
func (r HomeRegistry) Register(ctx context.Context, rawRoot, command, source string) (returnErr error) {
	resolved, err := ResolveExplicitDataRoot(rawRoot)
	if err != nil {
		return err
	}
	held, err := r.acquireLock(ctx)
	if err != nil {
		return err
	}
	defer func() { returnErr = lock.JoinRelease(returnErr, held, "home registry lock") }()

	doc, _, err := r.readUnlocked()
	if err != nil {
		return fmt.Errorf("read home registry: %w", err)
	}
	rootID, err := HomeID(resolved, true)
	if err != nil {
		return err
	}
	updated := HomeRecord{
		Root:        resolved,
		RootID:      rootID,
		UpdatedAt:   time.Now().UTC(),
		LastCommand: command,
		LastSource:  source,
	}
	kept := make([]HomeRecord, 0, len(doc.Homes)+1)
	var sourceTime time.Time
	var retiring bool
	for _, existing := range doc.Homes {
		if existing.Root == resolved || fsutil.SameDirectory(existing.Root, resolved) {
			retiring = retiring || existing.Root != resolved || existing.RootID != rootID
			// Several old paths can now point at this home. Only inherit
			// an inventory from the same deployment.
			if source == "" && existing.RootID == rootID && existing.LastSource != "" && existing.UpdatedAt.After(sourceTime) {
				updated.LastSource = existing.LastSource
				sourceTime = existing.UpdatedAt
			}
			continue
		}
		if _, statErr := os.Stat(existing.Root); !errors.Is(statErr, os.ErrNotExist) {
			kept = append(kept, existing)
		} else {
			retiring = true
		}
	}
	if retiring {
		if err := r.preserveClockPolicy(ctx); err != nil {
			return err
		}
	}
	return r.writeUnlocked(append(kept, updated))
}

// Records returns the saved hints without following their paths. Callers
// that need to access a deployment should use List to verify it first.
func (r HomeRegistry) Records() ([]HomeRecord, error) {
	if r.Dir == "" || !filepath.IsAbs(r.Dir) {
		return nil, errors.New("home registry directory must be absolute")
	}
	doc, _, err := r.readUnlocked()
	return doc.Homes, err
}

// List returns every registered BARN_HOME whose directory still exists on disk,
// sorted by path. Listing does not modify the registry.
func (r HomeRegistry) List(ctx context.Context) ([]HomeRecord, error) {
	records, err := r.Records()
	if err != nil {
		return nil, err
	}
	alive := make([]HomeRecord, 0, len(records))
	for _, record := range records {
		info, err := os.Stat(record.Root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			continue
		}
		// A ledger entry is only a hint. Check its identity before applying
		// Barn layout rules to a directory that may have been repurposed.
		if record.RootID != "" {
			matches, err := record.MatchesDirectory()
			if err != nil {
				return nil, err
			}
			if !matches {
				continue
			}
		} else {
			// Old ledgers without a marker require a real, applied deployment.
			if info, err := os.Lstat(record.Root); err != nil || !info.IsDir() {
				continue
			}
			if _, err := (Store{Root: record.Root}).ReadDeployment(); err != nil {
				continue
			}
		}
		record.Root, err = ResolveExplicitDataRoot(record.Root)
		if err != nil {
			return nil, err
		}
		alive = append(alive, record)
	}
	sort.Slice(alive, func(i, j int) bool { return alive[i].Root < alive[j].Root })
	return alive, ctx.Err()
}

// Remove drops one or more BARN_HOME paths from the soft ledger.
func (r HomeRegistry) Remove(ctx context.Context, roots ...string) (returnErr error) {
	if len(roots) == 0 {
		return nil
	}
	if _, err := os.Lstat(r.filePath()); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	targets := make(map[string]struct{}, len(roots))
	for _, raw := range roots {
		if raw == "" {
			continue
		}
		targets[filepath.Clean(raw)] = struct{}{}
		if canonical, err := fsutil.CanonicalPath(raw); err == nil {
			targets[canonical] = struct{}{}
		}
	}
	if len(targets) == 0 {
		return nil
	}
	held, err := r.acquireLock(ctx)
	if err != nil {
		return err
	}
	defer func() { returnErr = lock.JoinRelease(returnErr, held, "home registry lock") }()

	doc, exists, err := r.readUnlocked()
	if err != nil || !exists {
		return err
	}
	kept := make([]HomeRecord, 0, len(doc.Homes))
	changed := false
	for _, record := range doc.Homes {
		recordCanonical := record.Root
		if evaluated, canonErr := fsutil.CanonicalPath(record.Root); canonErr == nil {
			recordCanonical = evaluated
		}
		_, dropRaw := targets[record.Root]
		_, dropCanonical := targets[recordCanonical]
		if dropRaw || dropCanonical {
			changed = true
			continue
		}
		kept = append(kept, record)
	}
	if !changed {
		return nil
	}
	if err := r.preserveClockPolicy(ctx); err != nil {
		return err
	}
	return r.writeUnlocked(kept)
}
