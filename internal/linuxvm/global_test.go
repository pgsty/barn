package linuxvm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/identity"
	netpreflight "github.com/pgsty/barn/internal/network/preflight"
	"github.com/pgsty/barn/internal/platform"
	"github.com/pgsty/barn/internal/process"
	"github.com/pgsty/barn/internal/qemu"
	"github.com/pgsty/barn/internal/runtimepath"
	"github.com/pgsty/barn/internal/sshconfig"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/timejob"
)

func fixtureBarnQEMUProcess(t *testing.T, dataRoot, node, vmUUID string, pid int, sshPort uint16) process.LiveProcess {
	t.Helper()
	uid := os.Geteuid()
	canonicalRoot, err := fsutil.CanonicalPath(dataRoot)
	if err != nil {
		canonicalRoot = filepath.Clean(dataRoot)
	}
	runtimeDir, err := runtimepath.DirectoryForRoot(canonicalRoot, node, uid)
	if err != nil {
		t.Fatal(err)
	}
	mgmtMAC, err := identity.MAC("10.10.10.10", identity.NICManagement)
	if err != nil {
		t.Fatal(err)
	}
	invocation, err := qemu.Build(qemu.Config{
		Profile:   platform.Profile{OS: "darwin", Arch: "arm64", Machine: "virt", Accelerator: "hvf", CPU: "host", RequiresUEFI: true},
		Binary:    "/opt/homebrew/bin/qemu-system-aarch64",
		Name:      node,
		UUID:      vmUUID,
		CPUs:      2,
		Memory:    4 << 30,
		Firmware:  &qemu.Firmware{Code: "/opt/code.fd", Vars: filepath.Join(canonicalRoot, "nodes", node, "efivars.fd")},
		Root:      qemu.Disk{Path: filepath.Join(canonicalRoot, "nodes", node, "root.qcow2"), Serial: "barn-root"},
		Seed:      filepath.Join(canonicalRoot, "nodes", node, "seed.img"),
		QMP:       filepath.Join(runtimeDir, "qmp.sock"),
		PIDFile:   filepath.Join(runtimeDir, "qemu.pid"),
		SerialLog: filepath.Join(canonicalRoot, "nodes", node, "serial.log"),
		MgmtMAC:   mgmtMAC,
		Forwards:  []qemu.Forward{{Bind: "127.0.0.1", Host: sshPort, Guest: 22}},
		Detach:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	argv := append([]string{invocation.Binary}, invocation.Args...)
	return process.LiveProcess{
		Identity: process.Identity{
			PID:        pid,
			Executable: invocation.Binary,
			Started:    "kinfo:1700000000.000001",
			ArgvHash:   process.ExpectedArgvHash(invocation),
		},
		Argv: argv,
	}
}

func TestParseBarnQEMUProcessDistinguishesBarnFromForeignVMs(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	uid := os.Geteuid()
	dataRoot := filepath.Join(t.TempDir(), "lab-alpha")
	vmUUID := "7c9e6679-7425-40de-944b-e07fc1f90ae7"

	barnProc := fixtureBarnQEMUProcess(t, dataRoot, "meta", vmUUID, 4242, 53122)
	matched, ok := parseBarnQEMUProcess(barnProc, uid)
	if !ok {
		t.Fatal("valid Barn QEMU process was not recognized")
	}
	canonicalRoot, _ := fsutil.CanonicalPath(dataRoot)
	if matched.DataRoot != canonicalRoot || matched.Node != "meta" || matched.VMUUID != vmUUID || matched.Address != "10.10.10.10" || matched.CPUs != 2 || matched.Memory != 4<<30 || matched.SSHPort != 53122 || matched.Arch != "arm64" {
		t.Fatalf("unexpected parsed Barn QEMU metadata: %+v", matched)
	}

	// Unrelated QEMU processes (Lima/UTM/hand-run) and Mac runner processes must never match.
	foreign := []process.LiveProcess{
		{
			Identity: process.Identity{PID: 5001, Executable: "/opt/homebrew/bin/qemu-system-aarch64"},
			Argv:     []string{"/opt/homebrew/bin/qemu-system-aarch64", "-name", "lima-default", "-uuid", vmUUID, "-qmp", "unix:/tmp/lima/qmp.sock,server=on,wait=off"},
		},
		{
			Identity: process.Identity{PID: 5002, Executable: "/Applications/Barn.app/Contents/MacOS/barn-mac-runner"},
			Argv:     []string{"/Applications/Barn.app/Contents/MacOS/barn-mac-runner", "run", "--slot", filepath.Join(dataRoot, "mac", "slots", "mac1")},
		},
		func() process.LiveProcess {
			// Mismatched BARN_HOME in -serial vs -qmp runtime namespace hash.
			tampered := fixtureBarnQEMUProcess(t, dataRoot, "meta", vmUUID, 5003, 53123)
			for i := range tampered.Argv {
				if strings.HasPrefix(tampered.Argv[i], "file:") {
					tampered.Argv[i] = "file:" + filepath.Join(t.TempDir(), "other-home", "nodes", "meta", "serial.log")
				}
			}
			return tampered
		}(),
	}
	for index, candidate := range foreign {
		if got, matchedForeign := parseBarnQEMUProcess(candidate, uid); matchedForeign {
			t.Fatalf("foreign process %d matched as Barn QEMU: %+v", index, got)
		}
	}
}

func TestAnnotateForeignAddressesWithOwnersEnrichesAndInsertsFindings(t *testing.T) {
	t.Parallel()
	owners := map[string]ForeignAddressOwner{
		"10.10.10.10": {Root: "/tmp/barn-a", Node: "meta", PID: 48210},
		"10.10.10.11": {Root: "/tmp/deleted-lab", Node: "node-1", PID: 51204, Orphaned: true},
	}
	report := netpreflight.Report{
		Ready: true,
		Findings: []netpreflight.Finding{
			{
				Code:     "address.in_use",
				Severity: netpreflight.Error,
				Class:    netpreflight.Resource,
				Subject:  "10.10.10.10",
				Evidence: "10.10.10.10 already answers on port 22",
				Fix:      "stop the VM or service using it",
			},
		},
	}
	AnnotateForeignAddressesWithOwners([]string{"10.10.10.10", "10.10.10.11"}, owners, &report)
	if report.Ready || report.ExitCode != 6 || len(report.Findings) != 2 {
		t.Fatalf("annotated report = %+v", report)
	}
	if !strings.Contains(report.Findings[0].Evidence, "BARN_HOME=/tmp/barn-a") || !strings.Contains(report.Findings[0].Evidence, "pid 48210") || !strings.Contains(report.Findings[0].Fix, "barn stop") || strings.Contains(report.Findings[0].Fix, "barn nuke") {
		t.Fatalf("finding[0] = %+v", report.Findings[0])
	}
	if !strings.Contains(report.Findings[1].Evidence, "orphaned Barn node node-1") || !strings.Contains(report.Findings[1].Evidence, "BARN_HOME=/tmp/deleted-lab") || !strings.Contains(report.Findings[1].Fix, "barn ps") || strings.Contains(report.Findings[1].Fix, "barn nuke") {
		t.Fatalf("finding[1] = %+v", report.Findings[1])
	}
}

func TestDiscoverAndNukeGlobalPreservesMacAndImagesWhileReapingLinuxAndOrphans(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	userHome := t.TempDir()
	configHome := t.TempDir()
	t.Setenv("HOME", userHome)
	t.Setenv("XDG_CONFIG_HOME", configHome)

	registry, err := state.DefaultHomeRegistry()
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default ~/.barn: stopped 2-node deployment PLUS a Mac VM directory & images/ cache.
	fixture, _ := preparedStartFixture(t)
	defaultHome := fixture.Deployment.Root
	macSlotFile := filepath.Join(defaultHome, "mac", "slots", "mac1", "state.json")
	if err := os.MkdirAll(filepath.Dir(macSlotFile), 0o700); err != nil {
		t.Fatal(err)
	}
	const macPayload = `{"name":"mac1","state":"running"}`
	if err := os.WriteFile(macSlotFile, []byte(macPayload), 0o600); err != nil {
		t.Fatal(err)
	}
	imageFile := filepath.Join(defaultHome, "images", "d13", "d13-1-arm64.qcow2")
	if err := os.MkdirAll(filepath.Dir(imageFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imageFile, []byte("cached-image"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeDestroyKeyFixtures(t, defaultHome)
	if err := registry.Register(context.Background(), defaultHome, "up", ""); err != nil {
		t.Fatal(err)
	}

	// 2. Temporary residual BARN_HOME: keys only; nuke purges keys while leaving the directory shell intact.
	residualHome := filepath.Join(t.TempDir(), "barn-residual")
	if err := os.MkdirAll(residualHome, 0o700); err != nil {
		t.Fatal(err)
	}
	writeDestroyKeyFixtures(t, residualHome)
	if err := registry.Register(context.Background(), residualHome, "destroy", ""); err != nil {
		t.Fatal(err)
	}

	// 3. Pure cache BARN_HOME: images/ only, hidden by default in DiscoverGlobal.
	cacheOnlyHome := filepath.Join(t.TempDir(), "barn-cache-only")
	if err := os.MkdirAll(filepath.Join(cacheOnlyHome, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(context.Background(), cacheOnlyHome, "image pull", ""); err != nil {
		t.Fatal(err)
	}

	// 4. Orphaned BARN_HOME: directory already deleted, QEMU process still alive.
	orphanHome := filepath.Join(t.TempDir(), "barn-deleted")
	orphanProc := fixtureBarnQEMUProcess(t, orphanHome, "meta", "7c9e6679-7425-40de-944b-e07fc1f90ae7", 59123, 54001)

	// Install BOTH Linux ~/.ssh/barn_config and Mac ~/.ssh/barn-mac_config.
	if _, err := sshconfig.InstallManyForRoot(userHome, defaultHome, []sshconfig.Entry{{
		Name: "barn", Node: "meta", Aliases: []string{"meta"},
		User: "dba", Host: "127.0.0.1", Port: 2222,
		Identity:     filepath.Join(defaultHome, "keys", "id_ed25519"),
		KnownHosts:   filepath.Join(defaultHome, "keys", "known_hosts"),
		HostKeyAlias: "barn-fixture-meta",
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

	discoverOpts := GlobalDiscoverOptions{ForNuke: true,
		BarnVersion:  "test",
		CurrentHome:  defaultHome,
		DefaultHome:  defaultHome,
		UserHome:     userHome,
		Registry:     &registry,
		UID:          os.Geteuid(),
		UIDSet:       true,
		Processes:    []process.LiveProcess{orphanProc},
		ProcessesSet: true,
		InspectTime: func(context.Context) (timejob.Status, error) {
			return timejob.Status{Installed: true, Active: true, Scheduler: "launchd user agent", DataRoot: defaultHome}, nil
		},
	}

	discovered, err := DiscoverGlobal(context.Background(), discoverOpts)
	if err != nil {
		t.Fatal(err)
	}
	if discovered.Summary.Homes != 3 || discovered.Summary.OrphanedNodes != 1 || discovered.Summary.ResidualHomes != 1 {
		t.Fatalf("unexpected global summary: %+v (homes=%+v)", discovered.Summary, discovered.Homes)
	}
	if !discovered.Integrations.SSHConfig.Installed || !discovered.Integrations.TimeAuto.Installed {
		t.Fatalf("missing integrations: %+v", discovered.Integrations)
	}

	// IncludeEmpty exposes the cache-only BARN_HOME too.
	withEmptyOpts := discoverOpts
	withEmptyOpts.IncludeEmpty = true
	withEmpty, err := DiscoverGlobal(context.Background(), withEmptyOpts)
	if err != nil || withEmpty.Summary.Homes != 4 {
		t.Fatalf("IncludeEmpty homes = %d (%v), want 4", withEmpty.Summary.Homes, err)
	}

	var reaped []OrphanedQEMU
	timeDisabled := false
	nukeResult, err := NukeGlobal(context.Background(), discovered, GlobalNukeOptions{
		GlobalDiscoverOptions: discoverOpts,
		StopOrphan: func(_ context.Context, orphan OrphanedQEMU) error {
			reaped = append(reaped, orphan)
			return nil
		},
		DisableTime: func(context.Context, string) (bool, error) {
			timeDisabled = true
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("NukeGlobal failed: %v (%+v)", err, nukeResult)
	}
	if nukeResult.State != "nuked" || len(reaped) != 1 || !timeDisabled {
		t.Fatalf("unexpected NukeGlobal result: state=%s reaped=%d timeDisabled=%v result=%+v", nukeResult.State, len(reaped), timeDisabled, nukeResult)
	}

	// Residual BARN_HOME directory remains intact while its Linux keys are purged; Mac VM files, Mac SSH config, and images/ remain untouched!
	if info, err := os.Stat(residualHome); err != nil || !info.IsDir() {
		t.Fatalf("residualHome directory was unexpectedly removed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(residualHome, "keys", "id_ed25519")); !os.IsNotExist(err) {
		t.Fatalf("residualHome keys remained after nuke: %v", err)
	}
	if got, err := os.ReadFile(macSlotFile); err != nil || string(got) != macPayload {
		t.Fatalf("Mac VM state was modified by nuke: %q %v", got, err)
	}
	if got, err := os.ReadFile(imageFile); err != nil || string(got) != "cached-image" {
		t.Fatalf("Image cache was modified by nuke: %q %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(userHome, ".ssh", "barn_config")); !os.IsNotExist(err) {
		t.Fatalf("Linux SSH fragment remained after nuke: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(userHome, ".ssh", "barn-mac_config")); err != nil {
		t.Fatalf("Mac SSH fragment was touched by nuke: %v", err)
	}
}

func TestNukeGlobalPreservesUnexpectedNodeArtifactAndReportsPartial(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	userHome := t.TempDir()
	configHome := t.TempDir()
	t.Setenv("HOME", userHome)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	registry, err := state.DefaultHomeRegistry()
	if err != nil {
		t.Fatal(err)
	}

	cleanHome := filepath.Join(t.TempDir(), "barn-clean")
	if err := os.MkdirAll(cleanHome, 0o700); err != nil {
		t.Fatal(err)
	}
	writeDestroyKeyFixtures(t, cleanHome)
	_ = registry.Register(context.Background(), cleanHome, "destroy", "")

	dirtyHome := filepath.Join(t.TempDir(), "barn-dirty")
	dirtyNode := filepath.Join(dirtyHome, "nodes", "meta")
	if err := os.MkdirAll(dirtyNode, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(dirtyNode, "user-notes.txt")
	if err := os.WriteFile(sentinel, []byte("preserve-me"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = registry.Register(context.Background(), dirtyHome, "up", "")

	opts := GlobalDiscoverOptions{ForNuke: true,
		BarnVersion:  "test",
		CurrentHome:  cleanHome,
		DefaultHome:  filepath.Join(userHome, ".barn"),
		UserHome:     userHome,
		Registry:     &registry,
		UID:          os.Geteuid(),
		UIDSet:       true,
		ProcessesSet: true,
		InspectTime: func(context.Context) (timejob.Status, error) {
			return timejob.Status{Installed: false}, nil
		},
	}
	discovered, err := DiscoverGlobal(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	result, nukeErr := NukeGlobal(context.Background(), discovered, GlobalNukeOptions{GlobalDiscoverOptions: opts})
	class, _, _ := failure.Classify(nukeErr)
	if nukeErr == nil || class != failure.Partial || result.State != "partial" {
		t.Fatalf("expected partial failure, got err=%v class=%s result=%+v", nukeErr, class, result)
	}
	if _, err := os.Lstat(filepath.Join(cleanHome, "keys", "id_ed25519")); !os.IsNotExist(err) {
		t.Fatalf("cleanHome keys were not purged: %v", err)
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "preserve-me" {
		t.Fatalf("unexpected sentinel file was modified: %q %v", data, err)
	}
}
