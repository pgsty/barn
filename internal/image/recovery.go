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
	if s.ReferenceLockPath != "" {
		lockContext, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		held, err := lock.Acquire(lockContext, s.ReferenceLockPath, false)
		if err != nil {
			return err
		}
		defer func() { returnErr = lock.JoinRelease(returnErr, held, "cache recovery allocator lock") }()
	}
	path, err := s.Path(entry)
	if err != nil {
		return err
	}
	if s.CheckCacheInUse != nil {
		if err := s.CheckCacheInUse(ctx, entry, path, s.manager().Inspect); err != nil {
			return err
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	metadata, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || metadata.Uid != uint32(os.Getuid()) || metadata.Nlink != 1 {
		return errors.New("cache recovery requires an owned, unshared regular file")
	}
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

// Only fix permissions after proving the bytes and the owned file descriptor.
// Corrupt or shared backing files must never be made usable by skipping checks.
// Returns repaired=true with verified metadata when a writable cache file was
// proven intact and hardened to 0444, avoiding a second multi-GB hash pass.
func (s Store) repairCachePermissions(ctx context.Context, entry Entry) (string, Metadata, bool, error) {
	path, err := s.Path(entry)
	if err != nil {
		return "", Metadata{}, false, err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", Metadata{}, false, nil
	}
	if err != nil {
		return "", Metadata{}, false, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o222 == 0 {
		return "", Metadata{}, false, nil
	}
	handle, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", Metadata{}, false, err
	}
	defer func() { _ = handle.Close() }()
	opened, err := handle.Stat()
	if err != nil {
		return "", Metadata{}, false, err
	}
	metadata, ok := opened.Sys().(*syscall.Stat_t)
	if !ok || metadata.Uid != uint32(os.Getuid()) || metadata.Nlink != 1 || !os.SameFile(info, opened) {
		return "", Metadata{}, false, errors.New("cache permission repair requires an owned, unshared regular file")
	}
	hash := sha256.New()
	if opened.Size() > MaxArtifactSize {
		return "", Metadata{}, false, errors.New("cached image size exceeds supported byte counter range")
	}
	size, err := activity.CopyWithProgress(hash, handle, opened.Size()+1, s.Progress, activity.Event{Phase: "image-verify", Message: "Checking cache permissions and image bytes", TotalBytes: opened.Size()})
	if err != nil {
		return "", Metadata{}, false, err
	}
	if ctx.Err() != nil {
		return "", Metadata{}, false, ctx.Err()
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	if actual != entry.SHA256 || entry.ArtifactSize > 0 && size != entry.ArtifactSize {
		return "", Metadata{}, false, fmt.Errorf("%w: cached image bytes differ from the catalog", ErrIntegrity)
	}
	imageInfo, err := s.inspectAndValidateBase(ctx, path, entry, "cached")
	if err != nil {
		return "", Metadata{}, false, err
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(opened, current) {
		return "", Metadata{}, false, errors.New("cached image changed during permission repair")
	}
	if err := handle.Chmod(0o444); err != nil {
		return "", Metadata{}, false, err
	}
	verified := Metadata{Schema: MetadataSchema, Digest: actual, Format: "qcow2", VirtualSize: imageInfo.VirtualSize, ArtifactSize: size, Source: "local:" + path, ImportedAt: current.ModTime().UTC()}
	return path, verified, true, nil
}
