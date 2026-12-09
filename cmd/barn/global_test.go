package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pgsty/barn/internal/linuxvm"
	"github.com/pgsty/barn/internal/process"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/sshconfig"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/timejob"
)

func TestNukeConfirmationIsOptInAndRejectsBypassFlags(t *testing.T) {
	if err := confirmNuke(false, "nuke scope", nil, failingWriter{}); err != nil {
		t.Fatal(err)
	}
	for input, accepted := range map[string]bool{
		"y\n": true, "YES\n": true, " Yes \n": true,
		"n\n": false, "NO\n": false, "\n": false, "": false,
		"nuke\n": false, "y": false,
	} {
		var output bytes.Buffer
		err := confirmNuke(true, "nuke scope: 1 VM", strings.NewReader(input), &output)
		if accepted && err != nil || !accepted && !errors.Is(err, ErrCancelled) {
			t.Errorf("answer %q: %v", input, err)
		}
		if !strings.HasPrefix(output.String(), "nuke scope: 1 VM\n") || !strings.Contains(output.String(), "[y/N]") {
			t.Errorf("missing scope or yes/no prompt: %s", &output)
		}
	}
	for _, args := range [][]string{
		{"nuke", "--yes"},
		{"nuke", "-y"},
		{"nuke", "--force"},
		{"nuke", "meta"},
		{"ps", "meta"},
		{"status", "--all", "meta"},
		{"status", "-a", "meta"},
	} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != exitUsage {
			t.Fatalf("%v: code=%d stdout=%s stderr=%s", args, code, &out, &errOut)
		}
	}
}

func TestPSIsReadOnlyWhenNoDeploymentsExist(t *testing.T) {
	userHome := t.TempDir()
	configHome := t.TempDir()
	defaultBarnHome := filepath.Join(userHome, ".barn")
	t.Setenv("HOME", userHome)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("BARN_HOME", defaultBarnHome)
	globalDiscoverTestHook = func(opts *linuxvm.GlobalDiscoverOptions) {
		opts.Processes = nil
		opts.ProcessesSet = true
		opts.InspectTime = func(context.Context) (timejob.Status, error) { return timejob.Status{}, nil }
	}
	t.Cleanup(func() { globalDiscoverTestHook = nil })

	var out, errOut bytes.Buffer
	if code := run([]string{"ps"}, &out, &errOut); code != exitOK {
		t.Fatalf("empty ps failed: %d %s %s", code, &out, &errOut)
	}
	if _, err := os.Lstat(defaultBarnHome); !os.IsNotExist(err) {
		t.Fatalf("read-only ps created BARN_HOME: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(userHome, ".ssh")); !os.IsNotExist(err) {
		t.Fatalf("read-only ps created ~/.ssh: %v", err)
	}
}

func TestPSAndNukeAcrossMultipleBarnHomesPreserveMacAndImages(t *testing.T) {
	userHome := t.TempDir()
	configHome := t.TempDir()
	defaultHome := filepath.Join(userHome, ".barn")
	tempHome := filepath.Join(t.TempDir(), "temp-lab")
	cacheHome := filepath.Join(t.TempDir(), "cache-only")

	t.Setenv("HOME", userHome)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("BARN_HOME", defaultHome)
	globalDiscoverTestHook = func(opts *linuxvm.GlobalDiscoverOptions) {
		opts.Processes = []process.LiveProcess{}
		opts.ProcessesSet = true
		opts.InspectTime = func(context.Context) (timejob.Status, error) { return timejob.Status{}, nil }
	}
	globalNukeTestHook = func(opts *linuxvm.GlobalNukeOptions) {
		opts.DisableTime = func(context.Context, string) (bool, error) { return false, nil }
	}
	t.Cleanup(func() {
		globalDiscoverTestHook = nil
		globalNukeTestHook = nil
	})

	registry, err := state.DefaultHomeRegistry()
	if err != nil {
		t.Fatal(err)
	}

	// Home 1 (default ~/.barn): applied deployment state (no committed live QEMU), Mac VM slot, cached image, keys.
	for _, dir := range []string{
		filepath.Join(defaultHome, "keys"),
		filepath.Join(defaultHome, "mac", "slots", "mac1"),
		filepath.Join(defaultHome, "images", "d13"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(defaultHome, "keys", "id_ed25519"), []byte("key1"), 0o600); err != nil {
		t.Fatal(err)
	}
	macState := filepath.Join(defaultHome, "mac", "slots", "mac1", "state.json")
	if err := os.WriteFile(macState, []byte(`{"name":"mac1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cachedImg := filepath.Join(defaultHome, "images", "d13", "d13.qcow2")
	if err := os.WriteFile(cachedImg, []byte("qcow2-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	resolved := quickResolved(false, false)
	hash, err := spec.Hash(resolved)
	if err != nil {
		t.Fatal(err)
	}
	if err := (state.Store{Root: defaultHome}).WriteDeployment(state.DeploymentState{
		Schema: state.DeploymentSchema, BarnVersion: "test", SpecHash: hash, Resolved: resolved, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(context.Background(), defaultHome, "up", "barn.yml"); err != nil {
		t.Fatal(err)
	}

	// Home 2 (tempHome): residual keys only (directory shell stays intact after nuke).
	if err := os.MkdirAll(filepath.Join(tempHome, "keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tempHome, "keys", "id_ed25519"), []byte("key2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(context.Background(), tempHome, "destroy", ""); err != nil {
		t.Fatal(err)
	}

	// Home 3 (cacheHome): images/ only.
	if err := os.MkdirAll(filepath.Join(cacheHome, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(context.Background(), cacheHome, "image pull", ""); err != nil {
		t.Fatal(err)
	}

	// Install Linux and Mac SSH fragments.
	if _, err := sshconfig.InstallManyForRoot(userHome, defaultHome, []sshconfig.Entry{{
		Name: "barn", Node: "meta", Aliases: []string{"meta"},
		User: "dba", Host: "127.0.0.1", Port: 2222,
		Identity:     filepath.Join(defaultHome, "keys", "id_ed25519"),
		KnownHosts:   filepath.Join(defaultHome, "keys", "known_hosts"),
		HostKeyAlias: "barn-meta",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := sshconfig.InstallMac(userHome, filepath.Join(defaultHome, "mac"), []sshconfig.MacEntry{{
		Name: "mac1", User: "admin", Host: "192.168.64.2",
		Identity:     filepath.Join(defaultHome, "mac", "id_ed25519"),
		KnownHosts:   filepath.Join(defaultHome, "mac", "known_hosts"),
		HostKeyAlias: "barn-mac-1",
	}}, true); err != nil {
		t.Fatal(err)
	}

	// Switch BARN_HOME to an unrelated path and verify `barn --json ps` still sees defaultHome and tempHome.
	t.Setenv("BARN_HOME", filepath.Join(t.TempDir(), "elsewhere"))
	var out, errOut bytes.Buffer
	if code := run([]string{"ps", "--json"}, &out, &errOut); code != exitOK {
		t.Fatalf("ps --json failed: %d %s %s", code, &out, &errOut)
	}
	var psStatus linuxvm.GlobalStatus
	if err := json.Unmarshal(out.Bytes(), &psStatus); err != nil {
		t.Fatalf("decode ps JSON: %v\n%s", err, &out)
	}
	if psStatus.Summary.Homes < 2 || !psStatus.Integrations.SSHConfig.Installed {
		t.Fatalf("unexpected ps JSON: %+v", psStatus)
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"ps"}, &out, &errOut); code != exitOK || !strings.Contains(out.String(), "~/.barn") || !strings.Contains(out.String(), "temp-lab") {
		t.Fatalf("ps text output missing homes: code=%d out=%s err=%s", code, &out, &errOut)
	}

	// `barn status -a`, `barn status --all`, and `barn st -a` produce the same global view even when current BARN_HOME has no deployment.
	for _, args := range [][]string{{"status", "-a", "--json"}, {"status", "--all", "--json"}, {"st", "-a", "--json"}} {
		out.Reset()
		errOut.Reset()
		if code := run(args, &out, &errOut); code != exitOK {
			t.Fatalf("%v failed: %d %s %s", args, code, &out, &errOut)
		}
		var allStatus linuxvm.GlobalStatus
		if err := json.Unmarshal(out.Bytes(), &allStatus); err != nil || allStatus.Summary.Homes != psStatus.Summary.Homes {
			t.Fatalf("%v output mismatch: %v %+v", args, err, allStatus)
		}
	}

	// Declining `barn nuke --ask` leaves all state untouched and returns exitCancelled.
	input, err := os.CreateTemp(t.TempDir(), "nuke-decline")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = input.Close() })
	if _, err := io.WriteString(input, "n\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	prevStdin := os.Stdin
	os.Stdin = input
	t.Cleanup(func() { os.Stdin = prevStdin })

	out.Reset()
	errOut.Reset()
	if code := run([]string{"nuke", "--ask", "--json"}, &out, &errOut); code != exitCancelled {
		t.Fatalf("declined nuke --ask code=%d out=%s err=%s", code, &out, &errOut)
	}
	if _, err := os.Stat(filepath.Join(defaultHome, "state.json")); err != nil {
		t.Fatalf("declined nuke deleted state.json: %v", err)
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"nuke", "--json"}, &out, &errOut); code != exitOK {
		t.Fatalf("nuke --json failed: %d %s %s", code, &out, &errOut)
	}
	var nukeResult linuxvm.GlobalNukeResult
	if err := json.Unmarshal(out.Bytes(), &nukeResult); err != nil || nukeResult.State != "nuked" {
		t.Fatalf("unexpected nuke JSON: %v %+v\n%s", err, nukeResult, &out)
	}
	if _, err := os.Lstat(filepath.Join(defaultHome, "state.json")); !os.IsNotExist(err) {
		t.Fatalf("nuke left defaultHome state.json: %v", err)
	}
	if info, err := os.Stat(tempHome); err != nil || !info.IsDir() {
		t.Fatalf("nuke removed tempHome directory shell: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(tempHome, "keys", "id_ed25519")); !os.IsNotExist(err) {
		t.Fatalf("nuke left tempHome residual keys: %v", err)
	}
	if data, err := os.ReadFile(macState); err != nil || string(data) != `{"name":"mac1"}` {
		t.Fatalf("nuke touched Mac VM state: %q %v", data, err)
	}
	if data, err := os.ReadFile(cachedImg); err != nil || string(data) != "qcow2-bytes" {
		t.Fatalf("nuke touched cached image: %q %v", data, err)
	}
	if _, err := os.Lstat(filepath.Join(userHome, ".ssh", "barn_config")); !os.IsNotExist(err) {
		t.Fatalf("nuke left Linux SSH fragment: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(userHome, ".ssh", "barn-mac_config")); err != nil {
		t.Fatalf("nuke touched Mac SSH fragment: %v", err)
	}

	// Second nuke is idempotent.
	out.Reset()
	errOut.Reset()
	if code := run([]string{"nuke", "--json"}, &out, &errOut); code != exitOK {
		t.Fatalf("idempotent nuke failed: %d %s %s", code, &out, &errOut)
	}
}
