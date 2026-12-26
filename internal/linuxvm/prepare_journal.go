package linuxvm

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/naming"
)

const maxPrepareJournalBytes = 1 << 20

func validatePrepareJournal(path string, value prepareJournal) error {
	if value.Schema != 1 || !identity.ValidUUID(value.OperationID) || !identity.ValidUUID(value.VMUUID) || !naming.ValidNodeName(value.Node) || len(value.SpecHash) != 64 || value.StartedAt.IsZero() || value.UpdatedAt.Before(value.StartedAt) {
		return errors.New("prepare journal identity, hash, or time is invalid")
	}
	if _, err := hex.DecodeString(value.SpecHash); err != nil {
		return err
	}
	if filepath.Base(path) != "private-prepare.json" {
		return errors.New("prepare journal filename is invalid")
	}
	nodeDir := filepath.Dir(path)
	seen := make(map[string]struct{})
	for _, artifact := range value.Completed {
		if artifact.Path == "" || !filepath.IsAbs(artifact.Path) || filepath.Dir(artifact.Path) != nodeDir {
			return errors.New("prepare artifact escapes the node directory")
		}
		basename := filepath.Base(artifact.Path)
		dataName := strings.TrimSuffix(basename, ".qcow2")
		valid := (artifact.Kind == "root-overlay" && basename == "root.qcow2") ||
			(artifact.Kind == "seed" && basename == "seed.iso") ||
			(artifact.Kind == "nvram" && basename == "nvram.fd") ||
			(artifact.Kind == "data-disk" && strings.HasSuffix(basename, ".qcow2") && dataName != "root" && naming.ValidDiskName(dataName))
		if !valid {
			return errors.New("prepare artifact kind/path is outside the allowlist")
		}
		if _, duplicate := seen[artifact.Path]; duplicate {
			return errors.New("prepare journal repeats an artifact")
		}
		seen[artifact.Path] = struct{}{}
	}
	if value.Prepared && (value.Invocation.Binary == "" || !filepath.IsAbs(value.Invocation.Binary) || len(value.Invocation.Args) == 0) {
		return errors.New("prepared private journal lacks a typed invocation")
	}
	if !value.Prepared && (value.Invocation.Binary != "" || len(value.Invocation.Args) != 0) {
		return errors.New("partial private journal unexpectedly contains an invocation")
	}
	if value.StateCommitted {
		if !value.Prepared || value.StatePath != filepath.Join(nodeDir, "state.json") {
			return errors.New("committed private journal lacks the exact node state path")
		}
	} else if value.StatePath != "" {
		return errors.New("uncommitted private journal unexpectedly names state")
	}
	return nil
}

func readPrepareJournal(path string) (prepareJournal, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return prepareJournal{}, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() > maxPrepareJournalBytes {
		return prepareJournal{}, errors.New("prepare journal is unsafe")
	}
	var value prepareJournal
	if err := fsutil.ReadStrictJSON(path, maxPrepareJournalBytes, &value); err != nil {
		return prepareJournal{}, err
	}
	nodeDir := filepath.Dir(path)
	root := filepath.Dir(filepath.Dir(nodeDir))
	relative := filepath.Join("nodes", filepath.Base(nodeDir))
	value.StatePath = fsutil.RebaseRootAlias(root, value.StatePath, filepath.Join(relative, "state.json"))
	for i := range value.Completed {
		artifact := &value.Completed[i]
		artifact.Path = fsutil.RebaseRootAlias(root, artifact.Path, filepath.Join(relative, filepath.Base(artifact.Path)))
	}
	if err := validatePrepareJournal(path, value); err != nil {
		return prepareJournal{}, err
	}
	return value, nil
}
