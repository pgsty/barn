package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/lock"
	"github.com/pgsty/barn/internal/webclient"
)

type sourceHTTPError struct {
	Status int
	After  string
}

func (s Store) quarantineCache(ctx context.Context, entry Entry) (returnErr error) {
	if s.ReferenceLockPath == "" {
		return errors.New("cache recovery requires a reference lock path")
	}
	if s.CheckCacheInUse == nil {
		return errors.New("cache recovery requires an active reference check")
	}
	if err := ensurePrivateDir(filepath.Dir(s.ReferenceLockPath)); err != nil {
		return err
	}
	lockContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	held, err := lock.Acquire(lockContext, s.ReferenceLockPath, false)
	if err != nil {
		return err
	}
	defer func() { returnErr = lock.JoinRelease(returnErr, held, "cache recovery allocator lock") }()
	path, err := s.Path(entry)
	if err != nil {
		return err
	}
	if err := s.CheckCacheInUse(ctx, entry, path, s.manager().Inspect); err != nil {
		return err
	}
	handle, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return errors.New("cache recovery requires an owned, unshared regular file")
		}
		return err
	}
	info, statErr := handle.Stat()
	if statErr != nil {
		_ = handle.Close()
		return statErr
	}
	metadata, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || metadata.Uid != uint32(os.Getuid()) || metadata.Nlink != 1 {
		_ = handle.Close()
		return errors.New("cache recovery requires an owned, unshared regular file")
	}
	if info.Mode().Perm()&0o222 != 0 {
		// Normalize writable damaged files to read-only so subsequent prune
		// runs accept and clean up the quarantined artifact.
		if chmodErr := handle.Chmod(0o444); chmodErr != nil {
			_ = handle.Close()
			return chmodErr
		}
	}
	_ = handle.Close()
	quarantined := fmt.Sprintf("%s.corrupt-%d", path, time.Now().UnixNano())
	if err := os.Rename(path, quarantined); err != nil {
		return err
	}
	if err := fsutil.SyncDir(filepath.Dir(path)); err != nil {
		return err
	}
	s.Progress.Report(activity.Event{Phase: "image-recovery", Message: "Preserved damaged cache; fetching a verified copy"})
	return nil
}

func (err *sourceHTTPError) Error() string {
	return fmt.Sprintf("download returned HTTP %d %s", err.Status, http.StatusText(err.Status))
}

func retrySource(err error) bool {
	var response *sourceHTTPError
	if errors.As(err, &response) {
		return webclient.RetryableStatus(response.Status)
	}
	var connection *net.OpError
	var dns *net.DNSError
	return errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, errImageStalled) || errors.As(err, &connection) || errors.As(err, &dns) && (dns.IsTimeout || dns.IsTemporary)
}

func retryDelay(err error, attempt int) time.Duration {
	base := time.Duration(1<<attempt) * 500 * time.Millisecond
	var response *sourceHTTPError
	if errors.As(err, &response) {
		return webclient.RetryDelay(base, response.After)
	}
	return base
}

func officialFallback(repository string) string {
	trimmed := strings.TrimSuffix(strings.TrimSpace(repository), "/")
	switch trimmed {
	case strings.TrimSuffix(DefaultRepositoryURL, "/"):
		return MirrorRepositoryURL
	case strings.TrimSuffix(MirrorRepositoryURL, "/"):
		return DefaultRepositoryURL
	}
	if DefaultRepositoryURL == GlobalRepositoryURL && MirrorRepositoryURL == ChinaRepositoryURL {
		if canonical, ok := canonicalOfficialEndpoint(repository); ok {
			if canonical == GlobalRepositoryURL {
				return MirrorRepositoryURL
			}
			return DefaultRepositoryURL
		}
	}
	return ""
}

func (s Store) stageWithRetry(ctx context.Context, source, directory string, entry Entry) (string, int64, error) {
	for attempt := 0; ; attempt++ {
		path, received, err := s.stageSource(ctx, source, directory, entry)
		if err == nil {
			return path, received, nil
		}
		if ctx.Err() != nil {
			return "", received, ctx.Err()
		}
		if attempt >= 2 || !retrySource(err) {
			return path, received, err
		}
		delay := retryDelay(err, attempt)
		if delay > 30*time.Second {
			return path, received, err
		}
		s.Progress.Report(activity.Event{Phase: "image-retry", Message: fmt.Sprintf("Retrying image %s, attempt %d of 3", entry.Alias, attempt+2), Source: displayActivitySource(source)})
		if err := webclient.WaitRetry(ctx, delay); err != nil {
			return "", received, err
		}
	}
}

// repairCachePermissions replaces an unreferenced writable cache file with a
// fresh, verified, read-only inode so no previously opened writable file
// descriptor can mutate the cached backing image after verification.
// Referenced writable bases are refused rather than silently repaired.
func (s Store) repairCachePermissions(ctx context.Context, entry Entry) (returnErr error) {
	path, err := s.Path(entry)
	if err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o222 == 0 {
		return nil
	}
	if s.ReferenceLockPath == "" {
		return errors.New("cache permission repair requires a reference lock path")
	}
	if s.CheckCacheInUse == nil {
		return errors.New("cache permission repair requires an active reference check")
	}
	if err := ensurePrivateDir(filepath.Dir(s.ReferenceLockPath)); err != nil {
		return err
	}
	lockContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	held, err := lock.Acquire(lockContext, s.ReferenceLockPath, false)
	if err != nil {
		return err
	}
	defer func() { returnErr = lock.JoinRelease(returnErr, held, "cache permission repair allocator lock") }()
	if err := s.CheckCacheInUse(ctx, entry, path, s.manager().Inspect); err != nil {
		return err
	}
	handle, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer func() { _ = handle.Close() }()
	opened, err := handle.Stat()
	if err != nil {
		return err
	}
	metadata, ok := opened.Sys().(*syscall.Stat_t)
	if !ok || !opened.Mode().IsRegular() || metadata.Uid != uint32(os.Getuid()) || metadata.Nlink != 1 || !os.SameFile(info, opened) {
		return errors.New("cache permission repair requires an owned, unshared regular file")
	}
	if opened.Size() > MaxArtifactSize {
		return errors.New("cached image size exceeds supported byte counter range")
	}
	directory := filepath.Dir(path)
	temp, err := os.CreateTemp(directory, ".repair-*.partial")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	keep := false
	defer func() {
		_ = temp.Close()
		if !keep {
			_ = os.Remove(tempPath)
		}
	}()
	if err := temp.Chmod(0o600); err != nil {
		return err
	}
	hash := sha256.New()
	size, err := activity.CopyWithProgress(io.MultiWriter(temp, hash), handle, opened.Size()+1, s.Progress, activity.Event{Phase: "image-verify", Message: "Checking cache permissions and image bytes", TotalBytes: opened.Size()})
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	if actual != entry.SHA256 || (entry.ArtifactSize > 0 && size != entry.ArtifactSize) {
		return fmt.Errorf("%w: cached image bytes differ from the catalog", ErrIntegrity)
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Chmod(0o444); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if _, err := s.inspectAndValidateBase(ctx, tempPath, entry, "cached"); err != nil {
		return err
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(opened, current) {
		return errors.New("cached image changed during permission repair")
	}
	if err := os.Rename(tempPath, path); err != nil {
		return err
	}
	keep = true
	return fsutil.SyncDir(directory)
}
