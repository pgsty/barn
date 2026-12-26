package linuxvm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/pgsty/barn/internal/disk"
	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/identity"
	"github.com/pgsty/barn/internal/image"
	"github.com/pgsty/barn/internal/openssh"
	"github.com/pgsty/barn/internal/persistent"
	"github.com/pgsty/barn/internal/process"
	"github.com/pgsty/barn/internal/qmp"
	"github.com/pgsty/barn/internal/snapshot"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
	"golang.org/x/crypto/ssh"
)

type snapshotPlan struct {
	snapshot.Store
	disks            disk.Manager
	sshPath, sshUser string
	sources          map[string]string
	runtime          map[string]state.NodeState
	stamps           []snapshot.Stamp
}

func snapshotConflict(format string, args ...any) error {
	return failure.New(failure.Conflict, fmt.Errorf(format, args...))
}

func snapshotKeys(root string) (string, map[string][]string, error) {
	keys := filepath.Join(root, "keys")
	files := map[string][]byte{}
	for _, name := range []string{"id_ed25519", "id_ed25519.pub", "known_hosts"} {
		path := filepath.Join(keys, name)
		if err := (snapshot.Store{Root: root}).CheckPath(path); err != nil {
			return "", nil, err
		}
		data, _, err := fsutil.ReadBoundedRegular(path, 4<<20)
		if err != nil {
			return "", nil, err
		}
		files[name] = data
	}
	private, err := ssh.ParsePrivateKey(files["id_ed25519"])
	if err != nil {
		return "", nil, errors.New("cannot verify deployment private key")
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey(files["id_ed25519.pub"])
	if err != nil || !bytes.Equal(pub.Marshal(), private.PublicKey().Marshal()) {
		return "", nil, errors.New("deployment SSH keys do not match")
	}
	hosts := map[string][]string{}
	for rest := bytes.TrimSpace(files["known_hosts"]); len(rest) > 0; {
		marker, aliases, key, _, next, e := ssh.ParseKnownHosts(rest)
		if e != nil {
			return "", nil, e
		}
		if marker == "" {
			for _, a := range aliases {
				hosts[a] = append(hosts[a], ssh.FingerprintSHA256(key))
			}
		}
		rest = bytes.TrimSpace(next)
	}
	return ssh.FingerprintSHA256(pub), hosts, nil
}

func snapshotRuntime(ctx context.Context, node state.NodeState, procs []OrphanedQEMU, offline bool) error {
	if node.RootResize != nil || node.ResizeIncomplete {
		return snapshotConflict("node %s has unfinished resizing", node.Node)
	}
	if node.Phase != state.Stopped && (offline || node.Phase != state.Running) {
		return snapshotConflict("node %s is %s, stop it before restoring or finish the pending operation", node.Node, node.Phase)
	}
	observation, err := runtimeIdentityAuditor(2*time.Second)(ctx, node)
	if err != nil {
		return snapshotConflict("verify node %s: %v", node.Node, err)
	}
	for _, p := range procs {
		if (p.Node == node.Node || p.VMUUID == node.VMUUID) && (offline || p.Identity.PID != node.Process.PID || p.VMUUID != node.VMUUID) {
			return snapshotConflict("unmatched running QEMU for node %s", node.Node)
		}
	}
	if node.Phase == state.Stopped {
		if node.Process.PID != 0 || observation.Live {
			return snapshotConflict("cannot prove %s is stopped", node.Node)
		}
		return nil
	}
	if observation.Authority != "qmp" || !completeProcess(node.Process) || !process.MatchesLive(processIdentity(node.Process), node.Invocation) {
		return snapshotConflict("cannot verify running QEMU identity for %s", node.Node)
	}
	status, err := backupClient().QueryStatus(ctx, node.Runtime.QMP)
	if err != nil || !status.Running {
		return snapshotConflict("node %s is not running normally", node.Node)
	}
	return nil
}

func backupClient() *qmp.Client { return &qmp.Client{Timeout: 10 * time.Second, MaxRead: 16 << 20} }

func snapshotFiles(root string, recorded state.NodeState, def spec.Node, retained map[string]persistent.Record) ([]snapshot.File, error) {
	// The stored QEMU arguments must still match the original node record
	// byte for byte. Only filesystem operations use the current home.
	node, err := nodeFilesAtRoot(root, recorded)
	if err != nil {
		return nil, err
	}
	if err := validateNodeStorage(recorded); err != nil {
		return nil, err
	}
	var files []snapshot.File
	add := func(role, name, path string, size int64, persist bool) error {
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		f := snapshot.File{Node: node.Node, Role: role, Name: name, Path: rel, Size: size, Persistent: persist}
		if !f.Valid() || filepath.Join(root, rel) != path {
			return fmt.Errorf("unexpected %s path or size for %s: %s", role, node.Node, path)
		}
		files = append(files, f)
		return nil
	}
	serial, err := identity.DiskSerial(node.Node, "root")
	if err != nil {
		return nil, err
	}
	if err := add("root", "root.qcow2", node.RootDisk, def.RootDisk, false); err != nil {
		return nil, err
	}
	files[0].Serial = serial
	if len(node.DataDisks) != len(def.Disks) {
		return nil, errors.New("data disk set differs from applied state")
	}
	for i, d := range node.DataDisks {
		want := def.Disks[i]
		serial, err := identity.DiskSerial(node.Node, d.Name)
		if err != nil || d.Name != want.Name || serial != d.Serial || want.Size != d.Size || want.Mount != d.Mount || want.Persistent != d.Persistent {
			return nil, fmt.Errorf("data disk %s/%s identity mismatch", node.Node, d.Name)
		}
		if err := add("data", d.Name+".qcow2", d.Path, d.Size, d.Persistent); err != nil {
			return nil, err
		}
		f := &files[len(files)-1]
		f.Serial, f.Mount, f.FS = d.Serial, d.Mount, want.Filesystem
		if f.Path != f.Relative() {
			r, ok := retained[d.Path]
			if !ok || r.Serial != serial || r.Node != node.Node || r.Name != d.Name || r.Mount != d.Mount || r.Size != d.Size || (r.Filesystem != "" && want.Filesystem != "auto" && r.Filesystem != want.Filesystem) {
				return nil, fmt.Errorf("persistent ownership mismatch: %s", d.Path)
			}
		}
	}
	for _, boot := range []struct{ role, name, path string }{{"seed", "seed.iso", node.Seed}, {"nvram", "nvram.fd", node.NVRAM}} {
		if boot.path == "" && boot.role == "nvram" {
			continue
		}
		st, err := snapshot.Stat(boot.path)
		if err != nil {
			return nil, err
		}
		if err := add(boot.role, boot.name, boot.path, st.Length, false); err != nil {
			return nil, err
		}
	}
	return files, nil
}

func (p *snapshotPlan) verifyOffline(ctx context.Context, path string, f snapshot.File, base string) error {
	if f.Role == "seed" || f.Role == "nvram" {
		return nil
	}
	info, err := p.disks.Inspect(ctx, path)
	if err != nil {
		return err
	}
	if err := disk.ValidateRuntime(info, f.Role == "root"); err != nil {
		return err
	}
	if info.VirtualSize != f.Size || f.Role == "root" && (!sameHomeFile(p.Root, info.BackingFilename, base) || !sameHomeFile(p.Root, info.FullBackingFilename, base)) {
		return fmt.Errorf("snapshot disk size or base mismatch for %s", path)
	}
	return p.disks.CheckBase(ctx, path)
}

func (p *snapshotPlan) inspectLive(ctx context.Context, node state.NodeState, files []snapshot.File, base string) error {
	blocks, err := backupClient().BackupSources(ctx, node.Runtime.QMP)
	if err != nil {
		return failure.New(failure.Capability, fmt.Errorf("node %s: %w", node.Node, err))
	}
	return p.matchLiveDisks(blocks, files, base)
}

func (p *snapshotPlan) matchLiveDisks(blocks []qmp.Block, files []snapshot.File, base string) error {
	byNode := map[string]qmp.Block{}
	var nvram string
	for _, b := range blocks {
		if b.ReadOnly {
			continue
		}
		if _, exists := byNode[b.Node]; exists {
			return errors.New("duplicate writable QEMU device")
		}
		byNode[b.Node] = b
		if b.Format == "raw" {
			nvram = b.Node // QEMU assigns the writable pflash node name.
		}
	}
	for i, f := range files {
		if f.Role == "seed" {
			continue
		}
		path := filepath.Join(p.Root, f.Path)
		format, backing, name := "qcow2", "", fmt.Sprintf("data%d", i-1)
		switch f.Role {
		case "root":
			backing, name = base, "root"
		case "nvram":
			format, name = "raw", nvram
		}
		b, ok := byNode[name]
		if !ok || name == "" || b.Format != format || b.Image.Size != f.Size ||
			!sameHomeFile(p.Root, b.File, path) || !sameHomeFile(p.Root, b.Image.Backing, backing) {
			return fmt.Errorf("unexpected live disk for %s", path)
		}
		p.sources[f.Path] = name
		delete(byNode, name)
	}
	if len(byNode) > 0 {
		return errors.New("QEMU has additional writable disks")
	}
	return nil
}

func (p *snapshotPlan) inspectBase(ctx context.Context, n snapshot.Node) error {
	if err := p.CheckPath(n.Base); err != nil {
		return err
	}
	info, err := os.Lstat(n.Base)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0200 != 0 {
		return fmt.Errorf("snapshot base image missing or unsafe: %s", n.Base)
	}
	digest, err := snapshot.Digest(ctx, n.Base)
	if err != nil {
		return err
	}
	if digest != n.Image.Digest {
		return fmt.Errorf("base image SHA-256 mismatch for %s", n.Name)
	}
	base, err := p.disks.Inspect(ctx, n.Base)
	if err != nil {
		return err
	}
	if base.VirtualSize != n.Image.VirtualSize {
		return fmt.Errorf("base image virtual size mismatch for %s", n.Name)
	}
	return disk.ValidateBase(base)
}

// CPU and memory are host-side allocations. A restore leaves the currently
// committed allocations in place, including a pending next-boot invocation.
func snapshotSpecHash(d spec.Resolved, name string) (string, error) {
	node, ok := spec.NodeResolved(d, name)
	if !ok {
		return "", fmt.Errorf("missing snapshot target %s", name)
	}
	node.Nodes[0].CPUs, node.Nodes[0].Memory = 0, 0
	return spec.Hash(node)
}

func sameSnapshotSpec(saved, current snapshot.Node) bool {
	guest := func(n snapshot.Node) string {
		if n.Guest == "" {
			return n.Spec
		}
		return n.Guest
	}
	if guest(saved) != guest(current) {
		return false
	}
	if saved.Compatibility == "" {
		// Older snapshots can only prove an exact applied spec match.
		return saved.Spec == current.Spec
	}
	return saved.Compatibility == current.Compatibility
}

func snapshotCompatibility(root string, saved, now snapshot.Manifest) error {
	if saved.Home != now.Home || saved.Key != now.Key || len(saved.Nodes) != len(now.Nodes) || len(saved.Files) != len(now.Files) {
		return snapshotConflict("snapshot %s belongs to a different deployment, key or disk set", saved.Name)
	}
	for i, n := range saved.Nodes {
		current := now.Nodes[i]
		if sameHomeFile(root, n.Base, current.Base) {
			n.Base = current.Base
		}
		n.Mode, n.Start, n.End = current.Mode, time.Time{}, time.Time{}
		if sameSnapshotSpec(n, current) {
			n.Spec, n.Guest, n.Compatibility = current.Spec, current.Guest, current.Compatibility
		}
		if !reflect.DeepEqual(n, current) {
			return snapshotConflict("node %s no longer matches snapshot %s (identity, keys, image or applied spec)", n.Name, saved.Name)
		}
	}
	for i, f := range saved.Files {
		f.Bytes, f.Digest = 0, ""
		if f != now.Files[i] {
			return snapshotConflict("disk mapping changed for %s", f.Path)
		}
	}
	return nil
}

func (m Manager) planSnapshot(ctx context.Context, s snapshot.Store, out *SnapshotResult, saved *snapshot.Manifest, quick bool) (snapshotPlan, error) {
	p := snapshotPlan{Store: s, sources: map[string]string{}, runtime: map[string]state.NodeState{}}
	store := state.Store{Root: s.Root}
	applied, err := store.ReadDeployment()
	if err != nil {
		return p, err
	}
	if !quick {
		path, err := m.lookPath("qemu-img")
		if err != nil {
			return p, failure.New(failure.Capability, err)
		}
		p.disks = disk.Manager{QEMUImg: path, Runner: m.runner()}
	}
	p.sshUser = applied.Resolved.SSHUser
	selected := m.Nodes
	scope := "all"
	if len(selected) > 0 {
		scope = "group"
	}
	if saved != nil {
		scope = saved.Scope
		selected = nil
		for _, n := range saved.Nodes {
			selected = append(selected, n.Name)
		}
		if scope == "all" && len(selected) != len(applied.Resolved.Nodes) {
			return p, snapshotConflict("deployment membership changed")
		}
	}
	selected, err = selectedNodeNames(applied.Resolved, selected)
	if err != nil {
		return p, err
	}
	if len(selected) == 0 {
		return p, snapshotConflict("no nodes selected")
	}
	home, _, err := fsutil.ReadBoundedRegular(filepath.Join(s.Root, ".barn-home-id"), 64)
	if err != nil || !identity.ValidUUID(string(home)) {
		return p, errors.New("missing or invalid Barn home identity")
	}
	key, hosts, err := snapshotKeys(s.Root)
	if err != nil {
		return p, err
	}
	now := snapshot.Manifest{Schema: 1, Home: string(home), Key: key, Scope: scope, Name: out.Name, ID: out.ID}
	retained := map[string]persistent.Record{}
	records, err := persistent.Inspect(s.Root)
	if err != nil {
		return p, err
	}
	for _, r := range records {
		retained[r.Path] = r
	}
	verify := out.Action == "verify"
	var procs []OrphanedQEMU
	if !verify {
		procs, err = currentHomeProcesses(s.Root, GlobalDiscoverOptions{})
		if err != nil {
			return p, err
		}
	}
	byNode := make(map[string][]snapshot.File, len(selected))
	for _, name := range selected {
		n, err := store.ReadNode(name)
		if err != nil {
			return p, err
		}
		if _, err := os.Lstat(filepath.Join(s.Root, "nodes", name, "private-prepare.json")); !errors.Is(err, os.ErrNotExist) {
			return p, snapshotConflict("node %s has a pending prepare journal", name)
		}
		if _, err := store.ReadTransaction(name); !errors.Is(err, os.ErrNotExist) {
			return p, snapshotConflict("node %s has a pending prepare transaction", name)
		}
		hash, err := spec.NodeHash(applied.Resolved, name)
		if err != nil || n.SpecHash != hash {
			return p, snapshotConflict("node %s spec changed", name)
		}
		def, _ := nodeSpec(applied.Resolved, name)
		fingerprints := hosts[openssh.HostKeyAlias(n.VMUUID)]
		if len(fingerprints) == 0 {
			return p, snapshotConflict("no trusted SSH host key for %s, complete initial startup first", name)
		}
		sort.Strings(fingerprints)
		arch := invocationGuestArch(n.Invocation.Binary, n.Invocation.Args)
		cache := image.CacheFile(n.Image.Alias, n.Image.Release, arch, n.Image.Digest)
		if !filepath.IsLocal(cache) || strings.Contains(cache, "..") || arch == "" || !validImageDigest(n.Image.Digest) {
			return p, errors.New("invalid base image identity")
		}
		base := filepath.Join(s.Root, "images", cache)
		node := snapshot.Node{Name: name, UUID: n.VMUUID, Created: n.CreatedAt, Generation: n.Generation, Spec: hash, Guest: n.GuestSpecHash, Keys: fingerprints, Control: def.Control, Arch: arch, Image: n.Image, Base: base, Shares: def.Shares, Mode: "offline"}
		node.Compatibility, err = snapshotSpecHash(applied.Resolved, name)
		if err != nil {
			return p, err
		}
		node.Firmware = "bios"
		if n.NVRAM != "" {
			node.Firmware = "uefi"
		}
		if n.Phase == state.Running {
			node.Mode = "live"
		}
		files, err := snapshotFiles(s.Root, n, def, retained)
		if err != nil {
			return p, err
		}
		now.Nodes = append(now.Nodes, node)
		now.Files = append(now.Files, files...)
		for _, f := range files {
			if f.Persistent {
				now.Persistent++
			}
		}
		p.runtime[name] = n
		byNode[name] = files
	}
	// Report the entire proposed scope even if a VM cannot be captured.
	if saved == nil {
		out.Manifest = now
	} else if err := snapshotCompatibility(s.Root, *saved, now); err != nil {
		return p, err
	}
	if saved != nil && !quick && out.Action == "restore" {
		if err := prepareRestoreMetadata(s, *saved, ""); err != nil {
			return p, err
		}
	}
	verified := map[string]string{}
	for _, node := range now.Nodes {
		n, files, base := p.runtime[node.Name], byNode[node.Name], node.Base
		if !verify {
			if err := snapshotRuntime(ctx, n, procs, saved != nil); err != nil {
				return p, err
			}
		}
		if !quick {
			if prev, ok := verified[base]; ok && prev != n.Image.Digest {
				return p, errors.New("conflicting image digest")
			}
			if verified[base] == "" {
				if err := p.inspectBase(ctx, node); err != nil {
					return p, err
				}
				verified[base] = n.Image.Digest
			}
			if !verify && node.Mode == "live" {
				if p.sshPath == "" {
					p.sshPath, err = m.lookPath("ssh")
					if err != nil {
						return p, failure.New(failure.Capability, err)
					}
				}
				if err := p.inspectLive(ctx, n, files, base); err != nil {
					return p, err
				}
			}
		}
		for _, f := range files {
			active := filepath.Join(s.Root, f.Path)
			if err := s.CheckPath(active); err != nil {
				return p, err
			}
			stamp, err := snapshot.Stat(active)
			if err != nil {
				return p, err
			}
			p.stamps = append(p.stamps, stamp)
			out.RequiredBytes += stamp.Length
			if !verify && !quick && node.Mode == "offline" {
				if err := p.verifyOffline(ctx, active, f, base); err != nil {
					return p, err
				}
			}
		}
	}
	if saved != nil && !quick {
		out.RequiredBytes = saved.Bytes
		for _, f := range saved.Files {
			path := filepath.Join(s.Saved(saved.ID), f.Relative())
			digest, err := snapshot.Digest(ctx, path)
			if err != nil {
				return p, err
			}
			if digest != f.Digest {
				return p, fmt.Errorf("snapshot SHA-256 mismatch for %s", f.Path)
			}
			if err := p.verifyOffline(ctx, path, f, verifiedBase(now.Nodes, f.Node)); err != nil {
				return p, err
			}
		}
	}
	return p, nil
}

func verifiedBase(nodes []snapshot.Node, name string) string {
	for _, n := range nodes {
		if n.Name == name {
			return n.Base
		}
	}
	return ""
}

func snapshotPlanHash(action, manifestDigest string, m snapshot.Manifest, stamps []snapshot.Stamp) (string, error) {
	b, err := json.Marshal([]any{action, manifestDigest, m, stamps})
	if err != nil {
		return "", err
	}
	return fsutil.SHA256Bytes(b), nil
}

// syncReady flushes the filesystem containing Barn's marker, including on
// guests created by earlier Barn releases. This does not quiesce applications.
func (p snapshotPlan) syncReady(ctx context.Context, m Manager, node state.NodeState) error {
	keys := filepath.Join(p.Root, "keys")
	args := openssh.SSHArgsForInstance(p.sshUser, filepath.Join(keys, "id_ed25519"), filepath.Join(keys, "known_hosts"),
		openssh.HostKeyAlias(node.VMUUID), node.SSHPort, "sh", "-ec", "sync -f /var/lib/barn/ready.json && cat /var/lib/barn/ready.json")
	if args == nil {
		return fmt.Errorf("invalid snapshot SSH settings for %s", node.Node)
	}
	result, err := m.runner().Run(ctx, p.sshPath, args...)
	if err != nil {
		return fmt.Errorf("cannot flush guest readiness for %s over SSH, check guest access or stop it to save offline: %w", node.Node, err)
	}
	expected := spec.ReadyMarker{Node: node.Node, Generation: node.Generation, SpecHash: node.GuestSpecHash}
	if expected.SpecHash == "" {
		expected.SpecHash = node.SpecHash
	}
	var ready spec.ReadyMarker
	if err := json.Unmarshal(result.Stdout, &ready); err != nil || ready != expected {
		return snapshotConflict("node %s is missing a matching guest readiness marker, finish guest setup before online save", node.Node)
	}
	return nil
}
