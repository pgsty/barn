package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/pgsty/barn/internal/failure"
)

func TestUnreachableSourceNamesHostAndKeepsRetryableCause(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	_, getErr := http.Get("http://" + address + "/catalog.json")
	err = reachError(getErr)
	if got, want := err.Error(), "cannot reach "+address+": connection refused"; got != want {
		t.Fatalf("message = %q, want %q", got, want)
	}
	if _, _, next := failure.Classify(err); !strings.Contains(next, "--mirror") {
		t.Fatalf("next = %q", next)
	}
	if !retrySource(err) {
		t.Fatal("rewording hid the retryable transport error")
	}
}

func TestValidateCachedDigestMismatchHasFactualError(t *testing.T) {
	t.Parallel()
	dataRoot := t.TempDir()
	pathname := filepath.Join(dataRoot, "images", "u24", "fixture.qcow2")
	if err := os.MkdirAll(filepath.Dir(pathname), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pathname, []byte("corrupt"), 0o444); err != nil {
		t.Fatal(err)
	}
	entry := Entry{CacheFile: "u24/fixture.qcow2", SHA256: strings.Repeat("0", 64), Format: "qcow2", ArtifactSize: int64(len("corrupt"))}
	_, _, err := (Store{DataRoot: dataRoot}).ValidateCached(context.Background(), entry)
	if err == nil || !strings.Contains(err.Error(), "digest mismatch") || strings.Contains(err.Error(), "%!w") || strings.Contains(err.Error(), "<nil>") {
		t.Fatalf("digest mismatch error = %v", err)
	}
}

func TestValidateCachedSizeMismatchIsIntegrityError(t *testing.T) {
	t.Parallel()
	dataRoot := t.TempDir()
	data := []byte("valid bytes")
	digest := sha256.Sum256(data)
	pathname := filepath.Join(dataRoot, "images", "u24", "fixture.qcow2")
	if err := os.MkdirAll(filepath.Dir(pathname), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pathname, data, 0o444); err != nil {
		t.Fatal(err)
	}
	entry := Entry{CacheFile: "u24/fixture.qcow2", SHA256: hex.EncodeToString(digest[:]), Format: "qcow2", ArtifactSize: int64(len(data) + 1)}
	_, _, err := (Store{DataRoot: dataRoot}).ValidateCached(context.Background(), entry)
	if !errors.Is(err, ErrIntegrity) {
		t.Fatalf("size mismatch error = %v", err)
	}
}

func TestImportRejectsNonRegularSourceBeforeOpening(t *testing.T) {
	t.Parallel()
	dataRoot := t.TempDir()
	store := Store{DataRoot: dataRoot, QEMUImg: "/fake/qemu-img", Runner: pruneRunner{virtualSize: 1 << 30}}
	dirSource := t.TempDir()
	if _, _, err := store.Import(context.Background(), dirSource, ""); err == nil || !strings.Contains(err.Error(), "must be a regular file") {
		t.Fatalf("directory import error = %v, want regular file error", err)
	}
	fifo := filepath.Join(t.TempDir(), "source.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if _, _, err := store.Import(context.Background(), fifo, ""); err == nil || !strings.Contains(err.Error(), "must be a regular file") {
		t.Fatalf("FIFO import error = %v, want regular file error", err)
	}
	shortFile := filepath.Join(t.TempDir(), "tiny.bin")
	if err := os.WriteFile(shortFile, []byte("no"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := store.Import(context.Background(), shortFile, "")
	class, _, _ := failure.Classify(err)
	if err == nil || class != failure.Usage || !strings.Contains(err.Error(), "is not a qcow2 image") {
		t.Fatalf("short non-qcow2 error = %v (class=%s)", err, class)
	}
}
