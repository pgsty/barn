package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestSnapshotReadOnlyCommandsDoNotInitializeDeployment(t *testing.T) {
	root := filepath.Join(t.TempDir(), "unused")
	t.Setenv("BARN_HOME", root)
	for _, test := range []struct {
		args []string
		exit int
	}{
		{[]string{"list"}, exitOK},
		{[]string{"verify", "--all"}, exitOK},
		{[]string{"verify", "missing"}, exitConflict},
		{[]string{"verify"}, exitUsage},
		{[]string{"verify", "baseline", "--all"}, exitUsage},
		{[]string{"quarantine", "../bad", "--dry-run"}, exitUsage},
		{[]string{"save", "baseline", "--dry-run"}, exitConflict},
		{[]string{"restore", "baseline", "--dry-run"}, exitConflict},
		{[]string{"save", "baseline", "-d"}, exitConflict},
		{[]string{"restore", "baseline", "-d"}, exitConflict},
		{[]string{"delete", "baseline", "-d"}, exitConflict},
		{[]string{"quarantine", "62d8b216-a82e-4490-920d-bf48995ced72", "-d"}, exitConflict},
		{[]string{"restore", "baseline", "-d", "-y"}, exitUsage},
		{[]string{"delete", "baseline", "--dry-run", "--yes"}, exitUsage},
		{[]string{"quarantine", "62d8b216-a82e-4490-920d-bf48995ced72", "-d", "--yes"}, exitUsage},
		{[]string{"restore", "baseline", "node-1"}, exitUsage},
		{[]string{"save", "../escape", "--dry-run"}, exitUsage},
		{[]string{"save", "with_underscore", "--dry-run"}, exitUsage},
		{[]string{"delete", "baseline", "--expect-plan="}, exitUsage},
	} {
		var out, stderr bytes.Buffer
		code := run(append([]string{"--json", "snapshot"}, test.args...), &out, &stderr)
		if code != test.exit || !json.Valid(out.Bytes()) {
			t.Errorf("snapshot %v exit %d, stdout %s stderr %s", test.args, code, out.String(), stderr.String())
		}
		if _, err := os.Lstat(root); !os.IsNotExist(err) {
			t.Fatal("read-only operation created deployment files")
		}
	}
}
