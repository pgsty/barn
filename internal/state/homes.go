package state

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/lock"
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
	if configHome != "" {
		if !filepath.IsAbs(configHome) || strings.ContainsAny(configHome, "\x00\r\n") {
			return HomeRegistry{}, errors.New("XDG_CONFIG_HOME must be an absolute path")
		}
		return HomeRegistry{Dir: filepath.Join(filepath.Clean(configHome), "barn")}, nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		current, userErr := user.Current()
		if userErr != nil || current.HomeDir == "" {
			if err != nil {
				return HomeRegistry{}, err
			}
			return HomeRegistry{}, errors.New("current user has no home directory")
		}
		home = current.HomeDir
	}
	if !filepath.IsAbs(home) {
		return HomeRegistry{}, errors.New("user home directory must be absolute")
	}
	return HomeRegistry{Dir: filepath.Join(filepath.Clean(home), ".config", "barn")}, nil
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

// A path in the ledger is only a hint. A private, random marker follows
// the directory across renames and disappears when the directory is replaced.
func homeID(root string, create bool) (string, error) {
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
		return homeID(root, false)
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
	id, err := homeID(r.Root, false)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return id == r.RootID, err
}

// Register records or refreshes one BARN_HOME in the user ledger, preserving
// the spelling ResolveDataRoot returns while deduplicating symlink aliases.
func (r HomeRegistry) Register(ctx context.Context, rawRoot, command, source string) (returnErr error) {
	resolved, err := ResolveExplicitDataRoot(rawRoot)
	if err != nil {
		return err
	}
	canonical, err := fsutil.CanonicalPath(resolved)
	if err != nil {
		canonical = resolved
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
	rootID, err := homeID(resolved, true)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	kept := make([]HomeRecord, 0, len(doc.Homes)+1)
	replaced := false
	for _, existing := range doc.Homes {
		existingCanonical, canonErr := fsutil.CanonicalPath(existing.Root)
		if canonErr != nil {
			existingCanonical = existing.Root
		}
		if existingCanonical == canonical {
			updated := HomeRecord{
				Root:        resolved,
				RootID:      rootID,
				UpdatedAt:   now,
				LastCommand: command,
				LastSource:  source,
			}
			if updated.LastSource == "" {
				updated.LastSource = existing.LastSource
			}
			kept = append(kept, updated)
			replaced = true
			continue
		}
		if _, statErr := os.Stat(existing.Root); !errors.Is(statErr, os.ErrNotExist) {
			kept = append(kept, existing)
		}
	}
	if !replaced {
		kept = append(kept, HomeRecord{
			Root:        resolved,
			RootID:      rootID,
			UpdatedAt:   now,
			LastCommand: command,
			LastSource:  source,
		})
	}

	return r.writeUnlocked(kept)
}

// List returns every registered BARN_HOME whose directory still exists on disk,
// sorted by path. Listing does not modify the registry.
func (r HomeRegistry) List(ctx context.Context) ([]HomeRecord, error) {
	if r.Dir == "" || !filepath.IsAbs(r.Dir) {
		return nil, errors.New("home registry directory must be absolute")
	}
	doc, exists, err := r.readUnlocked()
	if err != nil || !exists {
		return nil, err
	}
	alive := make([]HomeRecord, 0, len(doc.Homes))
	for _, record := range doc.Homes {
		info, err := os.Lstat(record.Root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			continue
		}
		if _, err := ResolveExplicitDataRoot(record.Root); err != nil {
			return nil, err
		}
		id, err := homeID(record.Root, false)
		if errors.Is(err, os.ErrNotExist) || err == nil && id != record.RootID {
			// Old development ledgers lack the marker. An applied deployment
			// can still be independently verified; loose files cannot.
			if record.RootID == "" {
				if _, readErr := (Store{Root: record.Root}).ReadDeployment(); readErr == nil {
					alive = append(alive, record)
				}
			}
			continue
		}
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
	return r.writeUnlocked(kept)
}
