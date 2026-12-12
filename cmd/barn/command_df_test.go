package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pgsty/barn/internal/linuxvm"
)

func TestDFDoesNotCreateAHomeOrRequireAnInventory(t *testing.T) {
	root := filepath.Join(t.TempDir(), "unused")
	t.Setenv("BARN_HOME", root)
	t.Setenv("PATH", "")
	var out, stderr bytes.Buffer
	if code := run([]string{"--json", "df"}, &out, &stderr); code != exitOK {
		t.Fatalf("df exit %d: %s %s", code, &out, &stderr)
	}
	var report linuxvm.DiskUsage
	if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.Total.Files != 0 || report.AvailableBytes == 0 || len(report.Categories) == 0 {
		t.Fatalf("empty df: %v %s", err, &out)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("df created BARN_HOME")
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "events.jsonl"), []byte("event"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"df"}, {"df", "--details"}, {"--yaml", "df", "--details"}} {
		out.Reset()
		stderr.Reset()
		if code := run(args, &out, &stderr); code != exitOK || strings.Contains(out.String(), "events.jsonl") != (len(args) > 1) {
			t.Fatalf("%v: %d %s %s", args, code, &out, &stderr)
		}
	}
}
