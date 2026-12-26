# Changelog

Notable user-visible changes.

## 1.8.0 — 2026-12-26

- Apply Linux `vm_alias` changes with `barn up` without restarting running
  VMs or replacing disks. `barn plan` lists alias updates separately. Run
  `barn hosts install` again if you publish names to the host's `/etc/hosts`.
  Before downgrading to 1.7.0, reapply the original alias sets with the newer
  CLI. The older reader rejects the new `identity_aliases` state field.
- After moving `BARN_HOME`, leave a symlink at the old path. Barn can
  then reuse recorded disk paths and snapshots and resume interrupted
  Linux preparation or Mac VM recreation. Cleanup preserves the home link.
- Check Linux boot disks and qcow2 headers, backing paths and virtual
  capacities before stopping nodes for restart, reload or offline resize.
  Recheck file identities before launching QEMU or growing a disk.
- Keep clock exceptions with the registered home when it moves. Automatic
  SSH alias updates and removal require a matching home ID. Reinstall
  aliases once to update a legacy SSH fragment.
- Keep orphaned QEMU processes visible in `barn ps` when an old home link
  breaks. Ignore stale registry entries and a dangling default `~/.barn`
  during discovery. A broken link in the selected home path is an error.
- Limit node file checks during partial destruction to the selected nodes
  while still checking shared persistent disks.
- Accept data disk mount names ending in a hyphen during preparation,
  preservation and cleanup.
- Report a broken inventory symlink during `barn setup` without falling
  back to another inventory. Check for shared directory overlap even when the
  Barn home does not yet exist under a symlinked parent.
- Follow directory links before applying `..` in user paths, including
  inventories, shared folders, local IPSW files and `BARN_HOME`. Reuse the
  login account's clock job through a linked home and support symlinks
  to `~/.config/barn` and scheduler directories.

## 1.7.0 — 2026-12-13

- Save named Linux disk snapshots while guests run or while they are stopped.
  Restore the original nodes in place after stopping them. Attached persistent
  disks require separate approval. Use `--dry-run` and `--expect-plan` to
  bind scripted restores, deletions and quarantine moves to their previews.
- Check one snapshot with `barn snapshot verify NAME` or all saved records with
  `--all`. Isolate damaged records by ID with `barn snapshot quarantine`.
  `purge` and `nuke` remove managed snapshots and preserve quarantined files.
- Show virtual capacity, file size and allocated blocks with `barn df`.
  `--details` sorts individual files by allocated space. `barn doctor` now
  checks live backup support, host shares, the VirtIO time channel and the
  user scheduler.
- Check Linux guest clocks in the background by default at startup, after host
  sleep and every five minutes. Barn uses a per-user launchd or systemd timer
  and corrects drift over two seconds. Guests with the new VirtIO time agent
  use a dedicated QEMU port. Older guests can still use management SSH.
- Use `barn time auto disable` to stop automatic corrections across all Barn
  homes or append node names to exclude them in the current home. The setting
  survives restarts. Explicit `barn time sync` still works, and guest NTP
  settings are unchanged. Scripts that require the clock to be correct before
  continuing should run `barn time sync` after startup.
- Check disk alignment, mount paths, network conflicts and QEMU devices before
  replacing a VM. Preserve existing guest SSH files and other deployments'
  SSH aliases. Recheck networking and shared mounts on `up`.
- Boot from disk without requiring the optional iPXE network ROM. This also
  lets the bridge installation test run on minimal QEMU hosts.
- Keep plans, selected resizes and additive deployments consistent with
  committed VM identities and images. Stop destructive commands if the
  reviewed deployment changes before confirmation.
- Preserve macOS VM slot and subnet reservations during recreation.
- Refresh the Debian 12 and 13 images for amd64 and arm64. The embedded
  catalog is revision `2026121302`. Existing deployments keep their pinned images.
- Retire the Barn 1.4 Minisign keys. Official catalogs now ship only the
  ML-DSA-87 signature in `catalog.json.sig`. Upgrade the CLI before running
  `barn update` on a 1.4 installation.

## 1.6.0 — 2026-12-09

- Add `barn ps` (and `barn status -a` / `--all`) to list Linux deployments,
  running QEMU instances, residual persistent disks, orphaned Barn Linux QEMU
  processes, and active user integrations across every `BARN_HOME`.
- Add `barn nuke` to immediately power off and remove all Linux deployments,
  persistent data disks, keys, orphaned Barn Linux QEMU processes,
  `~/.ssh/barn_config`, and `barn time auto` across every `BARN_HOME`, while
  preserving image caches, Mac virtual machines, and the host network (`--ask`
  reviews the global scope first). Cleanup checks the confirmed directory, disk
  and process identities again under the deployment lock. When the top-level
  state file is missing, Barn can recover nodes from their committed records.
- Name the conflicting `BARN_HOME`, node, and PID when `barn up` or
  `barn network install` finds a private IP in use by another `BARN_HOME`, and
  check all `BARN_HOME` deployments before `barn network uninstall`.
- Build Barn with Go 1.27.5 and package it with GoReleaser 2.20.5.
- Update Minisign to 0.4.0, go-diskfs to 1.9.5, `golang.org/x/crypto` to
  0.60.0, `golang.org/x/net` to 0.64.0, LZ4 to 4.1.35, and XZ to 0.5.18.

## 1.5.0 — 2026-12-03

- Verify official catalogs with a detached ML-DSA-87 signature. The same schema 3
  catalog and SHA-256 image digests work with the Minisign sidecar for 1.4 clients.
  Official release manifests also have a detached signature over the existing
  SHA-256 checksum format.
  If you mirror the official catalog, copy both `catalog.json.sig` and
  `catalog.json.minisig`. After upgrading Barn, run `barn update --repo <mirror>`.
- Build a private image repository directly from `images/<name>-<version>-<arch>.qcow2`.
  `repo.yaml` remains available for explicit metadata. Local and custom HTTPS
  repositories can be unsigned. A local directory can be used immediately after
  a build, and `barn update --repo` refreshes just the selected repository.
- Default new Linux labs, generated inventories and the built-in image catalog
  to Debian 13 (`d13:stable`) on the host architecture. Existing labs keep
  their recorded default when an inventory omits `vm_image`.
- Update the embedded catalog to revision `2026120302`. Debian 12 and 13
  both use `20261130.2678.1` on amd64 and arm64, with XFS tools,
  `en_US.UTF-8` and the default `C.UTF-8` locale.
- Limit `barn network status` on Linux to KVM access, bridge prerequisites
  and network preflight. The full QEMU capability check remains in `barn doctor`.
- Fix the native Mac runner's lookup of the paired CLI in Homebrew layouts
  when a user stops a guest from its desktop window.

## 1.4.0 — 2026-11-27

- Add `barn image update` to refresh the catalog and download images in one
  command. Run it without arguments for cached images, or name the images to
  fetch. Use `--dry-run` to preview and `--prune` to remove unreferenced files
  after a successful update.
- Keep the active catalog, deployed VM backing files and registered aliases
  protected during cache cleanup, including concurrent catalog updates.
  Preview verifies cached bytes and preserves data-directory permissions.
- Power off running Linux VMs immediately via verified QMP quit during
  `barn purge` and `barn destroy --purge` instead of waiting for graceful guest
  shutdown, while preserving full runtime and disk cleanup.
- Set `d13:stable` to Debian 13.8 (`20261123.2671.1`) on amd64 and arm64 in
  catalog revision `2026112601`. Both images passed native boot, dual-interface
  SSH, root disk growth, and XFS persistence checks across a restart.
- Replace the catalog signing keys. Upgrade the Barn CLI to 1.4.0 before
  refreshing from an official repository that serves the new signature.

## 1.3.0 — 2026-11-23

Barn 1.3.0 adds Linux guest clock synchronization, shorthand image family and
architecture selectors, signed image catalog `2026112101`, macOS 27.2.1 base
selection, and a fix for macOS network installation and repair under Internet
Sharing.

- Add `barn time status` and `barn time sync` to measure Linux guest clocks
  against the host and force a verified correction over management SSH,
  including running guests without Internet access. Report uncertainty and
  guest NTP state separately.
- Check selected ready guests' clocks after startup commands, correcting offsets
  above two seconds. Surface failures as optional lifecycle warnings;
  `--no-wait` skips the check.
- Add opt-in `barn time auto enable/disable/status`. Reuse launchd calendar
  jobs or systemd user timers for bounded one-shot checks every minute and after
  resume. Skip busy deployments, retain the latest report, and detect recurring
  drift while guest NTP is synchronized. No Barn daemon or image rebuild is
  required; host and guest NTP configuration remain administrator-owned.
- Add shorthand image family aliases (`e`/`el`/`rocky` → `el10`, `u`/`ubuntu` →
  `u26`, `d`/`debian` → `d13`) and architecture-specific aliases (`a` suffix for
  `arm64`, `x` and `i` suffixes for `amd64`, such as `el10a`, `el10x`, `el10i`,
  `u24a`, `d12a`, `ea`, `ela`, `ua`, `da`) across `image info/pull`, `--image/-I`,
  and `vm_image`. To keep the 1.2.0 targets for `rocky` and `ubuntu`, use
  `el9` and `u24` respectively. Conflicting explicit `--arch/-A` or `BARN_ARCH`
  values (including `native`) fail consistently across all commands, while a
  YAML inventory's default `vm_arch: native` defers to an architecture-suffixed
  `vm_image` (and attributes the architecture source to that image). Omitting
  the image selects `u24`.
- Refresh image catalog to revision `2026112101`: Debian 12/13 cloud builds
  `20261117-2665` / `20261116-2664`, Rocky Linux 9.9 / 10.3, and Ubuntu
  22.04 / 26.04 cloud builds `20261109` / `20261108`, on both architectures.
  Rocky 10 images now include the signed kernel modules required by Docker's
  default networking. Retain all 17 previous artifacts and the `u24` default;
  mark `el8` and `u22` deprecated in the signed catalog as well.
- Mark `el8` (Rocky Linux 8) and `u22` (Ubuntu 22.04 LTS) as `deprecated` as
  support is phased out. Existing deployments and compatibility tests remain
  runnable and emit deprecation warnings; prefer `el9`, `el10`, `d12`, `d13`,
  `u24`, or `u26` for new labs.
- Pin first-time `barn mac setup` and `barn mac up` to Apple's macOS 27.2.1
  restore image (`26B131`). On a prepared Mac, `barn mac image update` selects
  the new base for future VMs. Existing VMs keep their current disks and builds.
- Fix macOS network installation and repair when Internet Sharing is active and
  the vmnet preferences contain neither a subnet address nor a mask. If preview
  cannot read the protected preferences, both fresh installation and repair of
  an existing matching network defer the check until approval, then verify both
  keys before writing network files or restarting `socket_vmnet`. Pre-mutation
  stops and clean rollbacks no longer report uncertain host mutations. A partial
  subnet or a conflict with a live address, route, or interface still blocks.
- Update `golang.org/x/crypto` to 0.59.0, `golang.org/x/net` to 0.63.0,
  `github.com/klauspost/compress` to 1.20.5, and `github.com/pierrec/lz4/v4`
  to 4.1.34. Sync the packaged dependency-license inventory.
- Build packages with GoReleaser 2.20.3, nFPM 2.49.0, and Syft 1.57.2.
  CI uses `actions/setup-go` v7.1.0, deadcode 0.53.0, and govulncheck 1.10.0.

## 1.2.0 — 2026-11-12

Barn 1.2.0 adds resource overrides, recoverable root-disk growth, configurable
lifecycle concurrency, and inventory-based host names.

- Change omitted Linux CPU/memory defaults from 2 vCPUs / 4 GiB to 1 vCPU /
  2 GiB. This also affects existing inventories that omit these fields. Set
  `vm_cpu: 2` and `vm_mem: 4GiB` explicitly to retain the earlier defaults,
  then inspect `barn plan` before applying changes. Existing applied VMs keep
  their resources until a resource-changing operation is requested.
- Add `vm_hosts` in `all.vars` for host-side service names and
  `barn hosts install -f INVENTORY` to preview or publish inventory names before
  creating VMs. Merge identical mappings case-insensitively and reject conflicting
  addresses. These mappings do not change VM identity or guest configuration.

- Require Go 1.27.4 for source builds, CI, and release artifacts. Refresh all
  direct and indirect requirements to their latest stable versions as of
  2026-11-11: `golang.org/x/sys` 0.50.0, `golang.org/x/term` 0.48.0,
  `golang.org/x/text` 0.44.0, and `github.com/klauspost/compress` 1.20.4.
  Update the packaged license inventory to match the reachable dependencies.
- Upgrade GoReleaser to 2.20.1, its bundled nFPM to 2.48.0, and Syft to
  1.57.1, with verified download checksums. The other pinned quality tools
  and GitHub Actions remain at their latest stable releases. Validate RPM
  payload timestamps against `SOURCE_DATE_EPOCH`, as preserved by nFPM 2.48.
- Add `--cpu/-C`, `--mem/-M`, `--scale/-S`, and `--disk/-D` alongside
  image and architecture inputs. Support corresponding `BARN_IMAGE`,
  `BARN_ARCH`, `BARN_CPU`, `BARN_MEM`, `BARN_SCALE`, and `BARN_DISK`
  overrides on configuration commands, with CLI values taking precedence.
  Scale inventory bases once, preserve selected-node scope and retry inputs,
  and save all six base settings when generating an inventory. Resize accepts
  CPU, memory, scale, and grow-only root disk targets.
- Grow existing root disks with `resize --disk/-D` or `BARN_DISK`. Stop QEMU
  before enlarging qcow2, then verify the guest disk, last plain ext4/XFS
  partition, and filesystem. Preserve VM identity and data, persist recovery
  stages before irreversible changes, and make repeated targets idempotent.
  Initially stopped VMs temporarily boot and return to stopped; shrinking
  and unsupported root layouts are rejected.
- Display effective VM resources as `SPEC` labels such as `2c4g` in plans,
  validation, status, setup, and lifecycle progress/results. Plans show old
  and desired specifications and root sizes separately; JSON retains numeric
  resources and includes their bases, multiplier, and input sources.

- Default Linux VM lifecycle concurrency to the logical CPU count minus two
  (minimum one). Add `--parallel/-p` to `up`, `start`, `stop`, `restart`,
  `reload`, `recreate`, `destroy`, and `purge`: zero runs all selected nodes
  concurrently, and a positive value sets the maximum. Preserve explicit
  overrides in retry commands and remove the previous fixed concurrency caps.

## 1.1.0 — 2026-11-09

Barn 1.1.0 adds image and guest-architecture overrides, live progress tables,
and more reliable resource resizing. The embedded signed image catalog remains
revision `2026110502`.

- Show live progress tables for Linux and macOS lifecycle operations, host
  setup, network changes, image transfers, and repository maintenance. Result
  tables and completion summaries use consistent plain-text labels; redirected
  output remains readable without terminal redraws. Freeze progress before
  prompts and errors.
- Use a stable ARM CPU model for cross-architecture QEMU TCG guests so the
  virtual CPU features match the UEFI firmware.

- Serialize offline resize from state inspection through stop and commit, so a
  concurrent start cannot invalidate the recorded QEMU process identity. Retain
  incomplete online resize state across partial hotplug failures and cancellation;
  status reports the mismatch and resize or restart can recover it.
- Preserve an explicit official `--repo` in lifecycle follow-up commands even
  when `BARN_REPO` selects another source. Plans for deployment-wide changes
  include uncreated nodes in the recreation scope and suppress premature `up`
  instructions.
- Restore automatic host preparation for missing native QEMU executables.
  Missing foreign Linux emulators now identify the manual dependencies instead
  of suggesting native-only `barn setup`.
- Upgrade YAML to `go.yaml.in/yaml/v4` 4.0.0 and `pflag` to 1.1.0,
  retaining the existing YAML input and output settings. Update the packaged
  dependency licenses and SBOM checks for the new module versions. Unfinished
  YAML documents now report the parser's EOF line in syntax errors.
- Add `--image/-I` and `--arch/-A` overrides to `up`, `plan`, `reload`,
  `recreate`, and `resize`. Overrides leave the inventory intact, apply images only to
  selected nodes, and remain present in retry commands. Existing VMs still
  require explicit recreation to change their image or architecture.
- Add `-I` for `init --image` and `setup --image`. Accept `x86_64`/`x64` as
  `amd64` and `aarch64`/`a64` as `arm64` in architecture overrides and `vm_arch`.
  Cross-architecture guests use the existing QEMU TCG compatibility mode.
- Keep node selectors and overrides in plan follow-up commands. Architecture
  changes now plan recreation of every existing node and resolve images for
  the requested architecture instead of reusing the previous guest image.
- Extend `--arch/-A` to generated `init`/`setup` inventories and named local
  image imports. Generated inventories retain their image and architecture
  during automatic network rebasing. `validate` accepts `--image/-I` and
  `--arch/-A` to check the same desired state as lifecycle commands.
- Standardize `image info` and `image pull` on `--arch/-A`, including the same
  architecture aliases and `native`; retain the previous `-a` spelling.

## 1.0.0 — 2026-11-05

Barn 1.0.0 is the first stable release. It hardens destructive operations,
data-disk recovery, catalog integrity, and process cancellation, and updates
the embedded catalog to
revision `2026110502` with Debian 13 image `20261103.2651.1`.

### Changed

- Publish on GitHub's regular release channel. `releases/latest` and the
  download installer without `BARN_VERSION` select 1.0.0.
- Update `golang.org/x/net` to 0.62.0 and `go.yaml.in/yaml/v3` to 3.0.6.
- Print the complete help when `barn` runs without a command, as `barn --help`
  does. `--json` and `--yaml` keep the `actions[]` document and exit 0.
- Accept `--yes` as the confirmation flag of `destroy`, `recreate`,
  `mac destroy`, and `mac recreate`. `--force` keeps working; `mac stop --force`
  still means power off.
- Confirm the host-preparation plan once on a terminal when `up`, `start`,
  `restart`, or `reload` prepares the host, as `barn setup` does. These
  commands no longer install packages or the Barn network without that
  confirmation.

### Fixed

- Refuse a whole-deployment `recreate` whose inventory no longer lists an
  existing node, before any node stops. Previously the omitted node was
  destroyed and not recreated. The confirmation now lists every node the
  operation replaces.
- Keep a deployment usable after destroying its control node. The peer that
  becomes the control node keeps a consistent state, so `ssh-config`, `hosts`,
  `exec`, and `provision` keep working. Update the inventory's control role
  before running `up` to install its control SSH access. Interrupted control
  hash writes recover on
  the next exclusive deployment operation; guest seed hashes are preserved.
- Send SIGTERM on command cancellation so `sudo` can forward it, and bound
  waiting for the direct child and inherited pipes with a 10-second grace
  period. Descendants that ignore or do not receive SIGTERM still require
  external supervision; this is not a process-tree termination guarantee.
- Keep catalog commands working after `barn image reset` on an earlier
  version followed by an upgrade. The reset selection now follows the running
  binary's embedded catalog and keeps the accepted high-water mark.
- Exit 7 (`integrity`, reason `catalog_signature` or `catalog_equivocation`)
  when an image catalog signature or signed revision does not verify, as
  documented, instead of exit 1.
- Preserve data disks with a partition table or an incomplete signature.
  Require recognized corruption diagnostics before resetting an ext4 or XFS
  filesystem; unsupported features and unknown checker failures leave data
  intact and report a warning. Existing guests receive the updated helper on
  their next `up` readiness check.
- Preserve base images referenced by interrupted Mac recreates during pruning.
  A malformed recovery journal prevents cleanup until its references are known.
- Apply the embedded catalog upgrade baseline to both official repositories.
  Accept a new trusted signature over identical catalog bytes, including repair
  of a damaged cached signature, while still rejecting revision equivocation.
- Preserve global networkd unit state when other host links exist or exclusive
  Barn ownership cannot be established during network uninstall.
- Recheck recreate scope under the destruction lock after preflight, and allow
  destroy to finish a mix of prepared nodes and interrupted dead destroys.
- Let explicit output flags override invalid environment defaults, and keep
  help available even with invalid `BARN_OUTPUT` or `BARN_VERBOSE`.
- Refuse to destroy the control node, before deleting anything, when its
  successor's committed prepare record cannot be finished; the error names
  the successor.
- Keep permission and I/O errors on a cached catalog signature as runtime
  failures; only verification mismatches and a missing signature exit 7.
- State in the destroy confirmation that a whole-deployment destroy removes
  the deployment state.

## 0.9.3 — 2026-10-31

Barn 0.9.3 is a reliability and workflow release for Linux labs and macOS
guests. It adds resource-only resizing, selected-node operations, flexible user
paths and shares, safer interrupted-operation recovery, and embedded catalog
revision `2026102802`.

### Added

- Add `barn resize` for CPU and memory changes from an edited inventory. Barn
  hot-plugs supported increases and automatically uses a stop/start fallback
  for decreases, older VMs, or platforms without the required QEMU support;
  VM identity, disks, and SSH keys are preserved.
- Add `--image` to `barn init` and generated `barn setup` templates so a lab
  can select an image alias, channel, or exact version when its inventory is
  created.

### Changed

- Embed the signed image catalog revision `2026102802`, covering 9 distribution
  families and 17 architecture-specific artifacts. The default remains
  Ubuntu 24.04 (`u24:stable`) on the host's native architecture.

### Fixed

- Preserve committed image identities when an active catalog rotates, so
  existing nodes remain plannable and reloadable while new and recreated nodes
  resolve against the current catalog.
- Recover interrupted Linux and macOS lifecycle, persistent-disk, and
  replacement operations from their journals; cancellation on hangup leaves a
  recoverable state for the next command.
- Make macOS `up --no-wait` report its actual readiness boundary: first-boot
  provisioning may continue after the VM process starts.

- Accept symlinked parent directories of `BARN_HOME` for Mac commands, including
  roots that do not exist yet, while retaining checks on Mac state paths.
- Keep existing Linux nodes plannable and reloadable after their pinned image
  release leaves the active catalog. Plans report committed image versions;
  new and recreated nodes still resolve their images before any existing VM stops.
- Allow `init` and `setup` through directory symlinks. Inventories, provision
  scripts, imported images, shared folders, and owned SSH directories may also
  be reached through symlinks. Existing output files still require `--force`;
  output-file symlinks are never overwritten or followed for writes.
- Resolve relative share sources beside the inventory's real file and expand
  `~/`. Allow readable directories owned by another user, overlapping sources,
  and multiple guest readers or writers under the caller's host permissions.
- Open Linux-guest shares on macOS through resolved directory paths instead of
  the unusable `/dev/fd` directory path. Persist the actual QEMU invocation before
  launch. Guests still need a kernel with 9p support.
- Cache imported images by content digest, allowing spaces, Unicode names, and
  different images with the same source basename without collisions. Reimporting
  identical bytes preserves existing aliases that use the old basename layout.
- Remove the 256-alias ceiling for local images. Reject oversized registry
  updates before writing, preserving the existing readable registry.
- Keep `BARN_HOME` usable when it is also the current working directory.
- Apply explicit node selections against the applied definitions of their
  peers. `up`, `reload`, `recreate`, and `plan` no longer require unrelated node
  edits to be applied together. Omitted peers remain intact, and conflicting
  addresses, aliases, control-node changes, or shared deployment settings are
  checked before any node is stopped or deleted.

- Accept relative paths and `~/` for `BARN_HOME`, local image repositories,
  catalog export, and `BARN_MAC_RUNNER`. Data roots, runtime directories, cache
  directories, and verified local archives support directory symlinks. Existing
  state keeps its stored path spelling for compatibility with macOS `/var`.
- Normalize guest mount paths and quote shell/fstab values correctly, accepting
  spaces, Unicode, and shell punctuation. Mac share names accept these characters
  too. Accept case-insensitive size units and binary `K/M/G/T` shorthand while
  preserving decimal `KB/MB/GB/TB` in inventories.
- Remove the 20-node inventory/provisioning ceiling, four-worker provisioning
  ceiling, 24-hour provisioning timeout ceiling, and eight-directory share
  ceiling. Actual subnet, backend device, deadline, and resource constraints
  still apply. Provisioning retains its 4 MiB script snapshot and SSH checks.
- Allow `vm_skip: true` external hosts to use hostnames or IPv6 inventory keys;
  validate IPv4 addresses only for managed virtual machines.
- Remove the 8 GiB image artifact ceiling for local inputs and catalog artifacts
  with declared sizes. Bound reads by the actual file or declared size, stop
  downloads on excess bytes, and continue verifying digests and qcow2 structure.
- Allow repository builds through directory aliases and shared writable roots,
  including a linked `repo.yaml`. Preserve output-file and artifact checks.
- Make `mac logs --lines` honor any positive requested line count, including
  diagnostics beyond the old 1 MiB tail and 10,000-line ceiling.
- Use every valid `+10000` fallback port instead of stopping after five attempts.

## 0.9.2 — 2026-10-30

Barn 0.9.2 bundles the signed and notarized native macOS guest component in
the Apple Silicon archive and Homebrew installation.

### Added

- Include `Barn.app` with the Darwin arm64 archive. The CLI, hosts helper and
  native runner come from one source commit and are checked as one payload.
- Install the matching `Barn.app` from Homebrew into the formula's private
  `libexec` directory so `barn mac` works without Go or Xcode.

### Changed

- Require `--` before remote commands for `ssh`, `exec`, `mac ssh`, and
  `mac exec`. SSH keeps shell command-line semantics; exec preserves separate
  argument boundaries. Use `sh -c` explicitly for shell operators.
- Sign the helper before embedding its final SHA-256 in the CLI, then verify
  the pair after archive composition.
- Refuse formal releases and Apple Silicon Homebrew installs when the native
  component is absent or lacks Developer ID and notarization metadata.

### Fixed

- Terminate OpenSSH option parsing before the destination for Linux and Mac
  guests, so remote `-V` and `-o...` commands cannot affect the local client.
- Distinguish missing `--`, extra selectors, and unknown nodes or machines in
  SSH/exec errors.

## 0.9.1 — 2026-10-22

Release assets contain the CLI and hosts helper for all four platforms, plus
Linux DEB/RPM packages. `Barn.app` remains a source preview in this release.

### Changed

- Rename the native Mac component to `Barn.app`, with application identifier
  `com.pgsty.barn` and Barn menu labels. The CLI continues to discover legacy
  `Barn Mac.app` bundles; the native protocol and VM state paths are unchanged.
- Require Go 1.27.3 for source builds, CI, release artifacts, and the
  standard-library license inventory.
- Update all direct, indirect, and dependency-test Go modules to their latest
  stable versions as of 2026-10-22, including the Go extended libraries,
  compression libraries, ASCII sets, and deep-comparison test helper.
- Refresh the pinned build and verification tools: GoReleaser 2.18.3,
  standalone nFPM 2.48.0, Syft 1.55.0, Staticcheck 2026.2.2,
  deadcode 0.52.0, golangci-lint 2.15.0, and govulncheck 1.9.0.
  GoReleaser retains its upstream bundled nFPM 2.47.0.
- Update the artifact upload/download and GoReleaser GitHub Actions to their
  latest stable releases, retaining commit pins and verified download hashes.

### Fixed

- Apply hardened-runtime signing to the standalone Mac runner and request a
  secure timestamp when signing with a certificate. Native payload validation
  also checks the app name, bundle identifier, and executable.
- Align native-app installation paths in the download installer and Homebrew
  formula with `Barn.app`.
- Align the release toolchain checks and dependency-license sources with
  `go.mod`, so builds and license verification use the upgraded versions.

## 0.9.0 — 2026-09-30

Barn 0.9.0 adds native macOS guests, a consistent error model, and recovery
for interrupted operations, with messages that explain the problem and next step.

Barn uses `barn`, `barn.yml`, `BARN_*`, and `~/.barn` throughout the CLI,
packages, host resources, and documentation.

### Added

- `barn mac` runs named macOS 27 virtual machines on Apple Silicon
  with macOS 27 or later. `mac up [name]` creates and starts a machine and
  waits for SSH and sudo; `mac open` shows its desktop; `mac ssh`/`exec` reach
  it with its own pinned key. Machines are copy-on-write clones of one unbooted
  base, have their own private network with a fixed address, share host
  folders and the text clipboard, and never read the Linux inventory. See
  [the Mac guide](https://barn.pgsty.com/docs/start/macos/).
- The macOS restore image comes only from Apple, after a confirmation that
  shows the download (or `--yes`), resumable and verified against Apple's
  SHA-256; `--ipsw` uses a local image, cloned on the same APFS volume instead
  of copied. Nothing in the Mac path runs as root.
- `mac stop` shuts down through macOS and powers off a machine that is still
  running after two minutes, saying so; `--force` powers off at once. `mac
  start --recovery` boots macOS Recovery. `mac configure` changes CPUs, memory,
  shared folders, the network and clipboard sharing; `mac recreate` replaces a
  machine with a fresh macOS of the same settings and address.
- `mac ssh-config --install` adds the machines to `~/.ssh/config`, and the first
  ready machine installs it automatically, so `ssh mac1` and editors with
  Remote-SSH work; lifecycle commands keep it current.
- `barn mac` needs its native component, `Barn Mac.app`. Releases include
  it when the native payload is Developer ID signed and notarized by Apple.
  `make mac-build` (Xcode 27) builds a local CLI and app bundle into `bin/mac`.

### Changed

- Embed Catalog `2026093001` with 41 artifacts across nine image families.
  Debian 12/13 and Rocky Linux 8/9 use Barn-normalized images; Ubuntu keeps
  the upstream image bytes. Debian includes offline XFS tools and
  `en_US.UTF-8`, with `C.UTF-8` retained as the default locale.
  Rocky Linux 8 images complete SELinux labeling offline, avoiding a full
  relabel and reboot during the first start while retaining Enforcing mode.
- Rocky Linux 8 uses its shipped RHEL chrony template and the `chronyd`
  service when cloud-init enables NTP. Guest user-data uses a scalar sudo
  rule accepted by all supported cloud-init schemas.
- Every failure has one shape: `error: <message>`, the failing program's last
  stderr lines when an external tool failed, and a `next:` line when there is
  one clear action. External failures name the program (`apt-get exited with
  status 100: …`, `brew timed out after 20m0s`) instead of dropping its stderr
  or printing its full argv; the argv is shown with `--verbose`.
- Exit codes keep their numbers with sharper meanings: `integrity` (7) now means
  only a failed digest, identity, or ownership check, and unclassified failures
  are `runtime` (1). Notable moves: no inventory for `up`/`plan` 4→2; unknown
  image, channel, or version 1→2 (and `validate` now reports it); import name
  collision 7→2; missing QEMU from image commands 1→3; node not running 1→4;
  setup and network download, sudo, and launchd failures 7→1/3; hosts name
  taken 7→4; vmnet busy 4→6.
- **JSON:** failures carry `error` from a closed set (`runtime`, `usage`,
  `capability`, `conflict`, `partial`, `resource`, `integrity`, `cancelled`,
  plus `remote_exit` for ssh/exec), an optional stable `reason`, `next`, and
  `command` for an external program. `recreate_required` and `nodes_removed`
  moved from `error` to `reason` (class `conflict`); network-preflight and
  persistent-disk deletion failures now carry the class of their cause, and
  `ssh-config` failures use the same envelope. `resource_conflict` is now
  `resource`. JSON output no longer escapes
  `<`, `>`, and `&`.
- A second barn command waits up to 10 minutes behind a running one and says
  which (`barn up (pid 4821, since 14:02:31)`); on timeout it exits 4 with
  reason `deployment_busy`. `status`, `ssh`, `exec`, `ssh-config`, and `hosts`
  do not wait: they show the recorded state with a `note:`.
- `network` and `hosts` install/uninstall ask for confirmation on a terminal
  (`[Y/n]` for install, `[y/N]` for uninstall). `hosts` plans without sudo, and
  `network install` on a Mac without a Barn network points to `barn setup`
  before any sudo prompt. Setup's plan states when it will use sudo and where
  socket_vmnet comes from; if it must switch to another /24 after the
  confirmation, it says so and asks again (unless `--yes`).
- `plan` lists each node's data disks, including the implicit 128 GiB `/data`.
  Sizes drop a trailing `.0` and use TiB from 1024 GiB.
- `logs --source events|qemu` prints one readable line per record; the QEMU
  argv appears only with `--verbose`.
- Bare `barn` and a plain `destroy` without a deployment succeed;
  `destroy --delete-persistent/--purge` without state points to `barn purge`,
  which removes retained disks. `--version` is accepted. `-f` completes YAML
  files only. `validate` accepts `--repo` to check images against that
  repository's catalog; an unreadable catalog is a warning, and imported local
  images are left to `up`.
- Inventory errors state the rule, value, and line (`line 3: host 10.10.10.10
  vm_mem = 10: must be at least 512 MiB …`), suggest the nearest `vm_*` key,
  and explain reserved addresses and paths. macOS warns about `vm_shares` at
  `validate` and `plan`. A share path through a symlink is still refused, now
  with the real path to write instead of a raw `too many levels of symbolic
  links`.

### Removed

- The `rm` alias for `purge`. Two letters no longer discard a lab.

### Fixed

- A node whose recorded QEMU PID now belongs to an unrelated process (typically
  after a host reboot) is recognized as stopped instead of blocking every
  command with advice to stop that process by hand.
- An interrupted `stop` whose VM kept running resumes as running; interrupted
  transitions name the finishing command instead of looping on `barn status`.
  `destroy` settles interrupted transitions itself.
- A failed first `up` recovers after the inventory is edited; unfinished node
  directories are rolled back by their journaled artifacts, not their old spec.
- A destroy interrupted after preserving a persistent disk can be retried.
- A guest error whose last stderr line contains a tab or escape sequence is
  reported with its stage and detail instead of an unreadable marker.
- `ssh` and `exec` refuse a near-miss node name (`did you mean pg-meta-1?`)
  instead of running it as a command on the default node. Only words shaped
  like node names (with a digit or `-`) are checked, so `ls`, `df`, or `wc`
  still run.
- A mistyped destroy/recreate confirmation says what was typed and that nothing
  changed.
- A symlinked or hard-linked `~/.ssh/config` (dotfile managers) is never edited;
  Barn publishes its fragment and asks once for the `Include` line.
- Doctor no longer recommends `destroy --force` for unreadable state or
  `recreate --force` for an unfinished create; `barn up` finishes the latter.
- `install.sh` distinguishes GitHub connectivity failures from release lookup
  errors, so its next step matches the actual problem.

> Historical entries below use the Barn name throughout. Dates, versions, changes,
> and validation limits are preserved from the original records. Version headings
> link to the restored release notes; old release downloads are no longer available.

## [0.8.0] - 2026-09-21

### Changed

- Embed Catalog `2026092001` with September 2026 Debian 12/13 and Ubuntu
  22.04/24.04/26.04 images (37 artifacts, including all 27 previous artifacts). Debian retains the offline XFS and
  `en_US.UTF-8` adjustments with `C.UTF-8` as its default; Ubuntu retains the
  upstream cloud-image bytes. Existing pinned versions are retained.

### Fixed

- macOS setup prepares the socket_vmnet source before requesting administrator
  authentication, so Homebrew cannot invalidate the credential needed for the
  ensuing network installation. Failed or cancelled downloads do not prompt.
- Include the previously published Debian locale adjustment in the checked-in
  image recipe and verify both locale postconditions before accepting a build.
- A missing host share fails only the affected node during `up` and `start`;
  independent nodes continue, including stopped peers when a new node cannot
  prepare. The error names the source, guest path, and required restoration;
  Barn never creates an empty replacement directory.
- macOS directory sharing now detects the unsupported directory-descriptor
  reopen before QEMU launch, and before destructive restart/reload/recreate.
  This improves diagnosis; macOS 9p sharing support is still unresolved. Source
  paths are not substituted in ways that bypass directory identity checks.
- Existing deployments recover a missing public key from their original private
  key during startup. Missing private keys never create a new VM login identity.
- `up` rechecks the installed control-node SSH key instead of trusting an old
  ready marker. A missing guest key reports a node-to-node SSH limitation while
  management access remains usable; restoring the original key clears it.
- Partial `start` and `restart` results still update SSH aliases for successful
  peers, including repaired management ports. Scoped retry instructions preserve
  the inventory, repository and applicable flags; `start` retries remain `start`.
- Setup and lifecycle retries share one operation ID. Bounded event logs remain
  readable before deployment state exists, including after failed first setup.
  Setup traces record phases and error categories without persisting arguments
  or authentication data; `setup --dry-run` does not create a trace.
- Successful persistent-disk deletion and purge report their final resource
  retention accurately, without contradictory intermediate preservation claims.
- Destroying the remaining deployment now preserves owned disks left by a
  previously removed node. Those disks no longer block later destroy/purge;
  unknown artifacts and incompatible identities are still rejected.
- Interactive `start`, `restart`, and `reload` now prepare missing host tools
  and repair an intact Barn network through the same setup flow as `up`.
- A missing or restrictive root-owned macOS vmnet log directory is recoverable
  without losing network ownership evidence. Diagnosis reports its actual mode
  and an exact repair command instead of false interface and route conflicts.
- `image info` can describe an uncached image without QEMU. Unknown aliases and
  unsupported architectures retain their catalog errors; registered local image
  failures retain their actual cause, including the integrity exit code.
- A missing deployment SSH public key is restored from the existing private key.
  A lost private key with a surviving public key now gives backup recovery
  guidance instead of generating a replacement identity.
- Setup retries temporary socket_vmnet download failures up to three attempts
  per source, cleans incomplete files, and honors cancellation and server
  cooldowns. Archive verification failures remain errors.

## [0.7.0] - 2026-09-16

### Changed

- Test labs remain usable when individual data disks, shares, guest hostnames,
  node-to-node SSH, or private-network checks fail. Guest limitations are grouped
  in the result, persisted for `status`, and included in JSON; usable limited
  guests return success. Guest identity and management SSH remain required.
- Guest limitations are cached separately from the schema-2 node documents,
  keeping those documents readable and destroyable by 0.6.0. A missing or
  damaged warning cache cannot block VM management.
- `barn up [node...]` automatically retries unfinished guest setup and updates
  old helpers without restarting running VMs. Healthy stages are skipped; there
  is no separate repair command.
- Writable shares fall back to read-only when guest access is insufficient,
  preserve that fallback on reboot, and retry writable access on the next `up`.
  Explicitly selected group-writable project directories are accepted without
  changing host permissions.
- Fast setup checks stay quiet; longer operations use one terminal progress
  area with elapsed time, download metrics, and per-node readiness. No-color
  terminals still redraw; pipes use throttled plain progress on stderr.
- Successful starts print a compact result and connection command. Partial
  results retain ready nodes and offer a scoped retry, including the inventory
  path. Narrow terminals use readable cards, with Unicode-aware alignment.
- SSH aliases, guest metadata refresh, and event-log failures are warnings after
  successful VM operations. Explicit integration commands still fail normally.
  Their lifecycle waits have separate time budgets, so an unavailable optional
  integration cannot consume the whole startup timeout. Verbose output records
  the elapsed time attributed to each foreground stage.
- First-use help and Homebrew caveats lead with `up` and `ssh`; `init` remains
  available for customization and `setup --yes` for unattended preparation.
- Setup checks host capabilities separately from deployment diagnostics, repairs
  an intact inactive Barn network, and installs the hosts helper on demand.
  Fresh untouched default inventories can select an available subnet with a
  backup of the original. Default templates are shorter; size errors include the
  file, line, input value, and a valid example.

### Fixed

- Unusable test data filesystems can be reset automatically by `up`, with an
  explicit notice that previous data was discarded (including persistent data
  disks). Healthy disks are reused; probe/tool failures, missing devices, busy
  mounts and backend I/O failures do not trigger formatting. Healthy repeated
  starts no longer run filesystem growth tools.
- Stopped VMs recover automatically from occupied management SSH ports; saved
  invocations, connection details and SSH aliases use the replacement port.
  Application forwards and running VM identities are preserved.
- Guest shares use per-user access checks, fixing newly created files that
  belonged to the wrong guest identity and could not subsequently be written.
- One failed disk/share does not skip the remaining independent mounts. Failed
  control-key installation retains the root-only staged key for retry; successful
  installation consumes it, and later retries validate the installed key.
- New qcow2 disks always use mode 0600 regardless of the host umask. Recreate
  and destroy can retain older owned disks created as 0644/0640, narrowing their
  permissions instead of refusing disks Barn itself created.
- Repeating `up` after an offline node-prepare failure safely clears recognized
  uncommitted artifacts before trying again, instead of failing with "file
  exists". Committed nodes, runtime artifacts and unrecognized files are kept.
- Guest initialization no longer depends on `example.com` being reachable.
  Offline guests finish their disks, shares and private-network setup. Bootstrap
  failures show `setup failed` with inspection/rebuild guidance instead of an
  ineffective SSH retry; rebuilding remains explicitly confirmed.
- `exec` preserves multiple remote arguments, including `sh -c` scripts, spaces
  and empty values. Single-string shell commands and `ssh` retain their syntax.
- `doctor` no longer scans unrelated guests across the entire shared subnet or
  reports other users' running VMs as conflicts. Lifecycle commands still probe
  the addresses they will actually use. Linux setup names its bridge correctly.
- Subsecond operations omit transient progress. Unattended first use points to
  `setup --yes` followed by `up`. Legacy-layout guidance preserves existing VM
  disks instead of suggesting deletion of the whole data directory.
- Failed lifecycle commands show the tool, exit code and cause without flooding
  the summary with QEMU arguments; verbose and JSON retain the full diagnostic.
- The installer detects an earlier Barn entry in PATH even when its own
  directory is already present, and prints a command for the installed binary.
- SSH host-key trust follows the VM UUID across port reuse. Permanent SSH access
  errors fail promptly, while readiness timeouts retain the last useful cause.
  An owned empty `known_hosts` permits the first connection after `--no-wait`;
  private keys, ownership, file modes, and link checks remain required.
- Transient image failures retry with resume and bounded backoff. Official
  repositories fail over to each other without bypassing digest checks; custom
  repositories remain exclusive. Server cooldowns above the retry budget skip
  that source. Resumed download speeds count only newly transferred bytes.
- Verified cache permissions can be repaired; damaged unreferenced cache files
  are preserved before replacement. Backing files referenced by nodes or pending
  transactions are never moved automatically.
- Starting from applied state can prepare the host without creating a new
  inventory. Repeating interrupted starts preserves readiness facts and partial
  results instead of discarding successful nodes.

## [0.6.0] - 2026-09-05

### Changed

- New inventories and the built-in image catalog default to Ubuntu 24.04
  (`u24:stable`). Existing disks are not replaced automatically. Set
  `vm_image: d13` in old inventories that relied on the implicit Debian default.
- Embedded Catalog `2026090501` includes the already-published Debian 12/13 and
  Rocky Linux 8/9 image updates, keeping its stable channels aligned with the
  official repositories.
- `plan` works before host setup and shows exact image versions, total resources,
  configuration changes, pending starts, and disk replacement effects.
- Default status tables show image and resource information. One degraded node
  no longer hides the rest of the deployment; per-node errors remain visible.
- Starting commands refresh Barn-managed guest hostnames and control-node SSH
  configuration, including existing peers after expansion or removal. Managed
  guest SSH entries accept recreated lab nodes without manual known_hosts cleanup.

### Fixed

- Selected recreate checks remaining configuration conflicts before deleting
  disks; reload checks startup dependencies before stopping existing guests.
- Destroy and stop read their state under the deployment lock. Runtime cleanup
  preserves listening sockets/live pidfiles, and lifecycle tests use isolated
  runtime directories.
- Invalid integer sizes, fractional CPU counts, and extra YAML documents are
  rejected without truncation or overflow.
- Corrupt deployment state retains its error/path, failed image digest checks
  return integrity errors, and SSH status 255 is passed through consistently.
- ALL_PROXY/all_proxy now supplies a fallback while honoring scheme-specific
  proxies and NO_PROXY. Custom init output paths have usable next commands.
- SSH shorthand help matches its convenience behavior, presentation flags
  respect option values, and --no-wait no longer claims guest readiness.

## [0.5.0]

### Added

- `barn purge` (alias `barn rm`) discards the complete applied deployment
  without a confirmation prompt. It deletes every VM, persistent data disks,
  deployment keys and state, and the default SSH client fragment while keeping
  the verified image cache and host-global network. The command is idempotent
  when no deployment exists and still refuses unidentifiable residual node
  artifacts instead of deleting them by path alone.
- The official-image pipeline has an eight-target, digest-pinned candidate
  matrix for Debian 12/13 and Rocky Linux 8/9 on amd64/arm64. Package inputs
  are installed offline from an exact minimal closure, recorded in the SBOM
  and provenance, and can be assembled into a separate unsigned `testing`
  repository without an upstream artifact fallback.

### Changed

- The pinned build and CI toolchain now uses Go 1.27.1, GoReleaser 2.18.0,
  golangci-lint 2.13.2, `golang.org/x/crypto` 0.56.0, and the latest selected
  transitive archive/image modules.
- The default official image repository is now `https://repo.pigsty.io/barn`.
  Downloading commands accept long-only `--mirror` to select
  `https://repo.pigsty.cc/barn`; an explicit `--repo` remains highest
  priority, ahead of `--mirror`, `BARN_REPO`, and the default.
- Catalog upstream URLs are provenance metadata rather than fallback download
  sources when a repository is selected. Catalog SHA-256, artifact size, and
  virtual size identify the final repository qcow2.

### Fixed

- Rocky Linux 8 candidates provide a working `/usr/bin/python3`, remove legacy
  interface naming state, and make the SSH drop-in Include effective. Rocky
  Linux 9 candidates remove the same legacy networking state. Debian 12/13
  candidates include the XFS userspace needed by Barn data disks.

## [0.4.0]

### Changed

- Pigsty inventory `vm_disks[].fs` now defaults to `auto`: a blank disk is
  formatted XFS when the guest has `mkfs.xfs` and ext4 otherwise, the same
  choice the Pigsty Vagrant flow makes, so the default `/data` disk works on
  Debian and Ubuntu images that ship without xfsprogs. Explicit `xfs` and
  `ext4` never fall back. Deployments created with the old `xfs` default are
  not reported as drift and their persistent disks stay compatible: `auto`
  matches whatever the guest already formatted.
- On a terminal, `barn up` runs `barn setup` itself when the fixed-IP
  network has never been installed on the host, then continues. `barn init`
  points at `barn up` as the next step.
- One output style across commands: lifecycle commands and `status` print a
  node table (`NAME STATE ADDRESS SSH ARCH PID`) and, after `up`, a
  `next: barn ssh <node>` hint; `plan` prints one `no changes` line or only
  the rows that change; `validate` prints one line; `image list` prints the
  catalog revision and origin plus an aligned table; `network status`,
  `doctor`, and preflight errors use plain sentences without machine codes;
  `spec hash` and other internals moved to `--json`.
- `barn ssh <node> -- '<shell line>'` and `barn exec` pass the remote
  command exactly as OpenSSH does, so `barn ssh meta -- 'df -h /data; id'`
  works.

### Fixed

- Guest bootstrap failures carry the failing command's last message, so
  readiness reports `guest bootstrap failed during data-disks: xfs requested
  but mkfs.xfs is unavailable` instead of only an exit status.
- Errors about an unknown node name list the nodes the deployment has.

## [0.3.0]

### Added

- `barn update` fetches the configured image repository's catalog, verifies
  it, and activates it; `image sync` remains the exact-URL/file recovery path.
  Neither operation updates the Barn executable.
- Pigsty inventory `vm_disks[].fs` accepts explicit `auto`: blank disks prefer
  XFS when its formatter is available and otherwise use ext4. Omitting `fs`
  retains the XFS default.
- Partial multi-node failures name each failed node with its stage and error
  (`2 of 3 node(s) failed: ...`), in text and in the JSON `failures` array,
  and point at `barn logs <node>` when a guest did not become ready.

### Changed

- Barn no longer refreshes the image catalog automatically. `up`, `plan`,
  and ordinary `image` commands use the catalog embedded in the installed
  release or the one last activated by explicit `barn update`/`image sync`,
  so normal resolution never touches the network for catalog metadata.
- Guest network configuration matches interfaces by MAC address and no longer
  renames them to `mgmt0`/`private0`; interface names inside the guest are not
  a Barn contract.
- `up` and `start` recheck readiness for already-running guests without
  restarting QEMU; `--no-wait` skips the check.
- The management-network egress check retries three times instead of hanging
  on one connection.
- `image reset-manifest` is now `image reset` (the old name remains as an
  alias). Image output and help say "catalog" and "revision" consistently.
- The `ss` command is gone; `up` already installs the SSH client
  configuration, and `ssh-config --install` remains.
- Short flags: commands that read an Inventory use `-f` only for `--file`;
  `logs -f` retains the conventional `--follow`. `--force`, `--rollback`, and
  ssh-config `--remove` have no shorthand, and `--name` no longer takes `-n`.
  Root aliases `cp`, `h`, `i`, and `p` were removed.
- Drift and plan hints suggest `barn recreate <node>` and
  `barn destroy <node>` without `--force`; the interactive confirmation
  covers terminals.
- Error messages drop the internal `private` prefix; the missing-inventory
  error points at `barn init`; `hosts install` without a deployment reports
  the shared `no deployment state found` message with exit 4; an SSH
  configuration failure after a successful lifecycle step exits 5.
- `status` no longer prints a trailing `deployment status` line, and
  `image list` no longer prints digests (use `image info` or `--json`).

### Fixed

- Guest bootstrap failures publish a stage marker, so readiness returns
  `guest bootstrap failed during <stage>` instead of waiting for the full SSH
  timeout, and readiness timeouts report ssh's last error instead of the
  probe's argument list.
- A partially successful lifecycle operation still reconciles the SSH client
  configuration for every committed node.
- Multi-node create no longer reports every guest ready before inspecting the
  per-node readiness outcomes.
- Network preflight failures include the suggested fix in text output, not
  only in JSON.
- `hosts install` now distinguishes a missing deployment (exit 4) from corrupt
  or unsafe deployment state (exit 7) instead of masking every read failure as
  "no deployment state found".

## [0.2.0]

A correctness and hygiene release: every command boundary behaves the same
way under signals, structured output, and misspelled input, and the tree now
carries the gates that keep it that way. The engine, the inventory format, the
state layout, and the embedded image catalog (revision 2026082903) are
unchanged.

### Fixed

- Fixed-IP network preflight now permits less-specific VPN exclusion routes,
  such as a physical-interface `10.0.0.0/8` surrounding Barn's owned
  `10.10.10.0/24`; equal or more-specific foreign routes, overlapping
  interfaces, and a missing owned route remain hard failures.
- New and recreated guests remove both the released
  `# barn-project-host` marker and its replacement before writing only
  `# barn-deployment-host`, so the 0.2 terminology migration converges
  without duplicate `/etc/hosts` rows.
- Selected `up` and incremental scale-out now resolve/download images only for
  nodes being created, preserve committed peer ports and UUIDs, show desired
  nodes without state as `absent`, and generate SSH/host integrations from the
  committed node set instead of failing on uncreated inventory peers.
- Whole start/stop/restart/destroy and persistent-disk validation now tolerate
  desired nodes that have not been created while retaining fail-closed checks
  for every committed node and retained disk.
- `SIGINT`/`SIGTERM` now cancel long-running commands through Cobra's context,
  stop progress output, release normal deferred resources, and exit 130 with
  one structured cancellation result; Ctrl-C inside SSH remains remote.
- `barn reload` is one engine operation: definition drift and removed
  nodes are refused before any node stops, and `--json`/`--yaml` emit a
  single document instead of one per phase.
- `barn ssh` and `barn exec` refuse a misspelled node before `--` instead
  of running it as a command on the control node.
- Unknown or repeated node selectors are usage errors (exit 2) reported before
  host preflight or a confirmation prompt, not runtime errors after them.
- `barn destroy` asks for the same `destroy` token whether or not nodes are
  selected, and prints the exact scope (nodes, disks, keys, state) first.
- Refusing or leaving `barn setup` confirmation unanswered, and mismatching
  the `destroy`/`recreate` token, now return one cancellation result and exit
  130; only an answered setup prompt defaults to yes. Running `setup` without
  `--yes` on a pipe is a usage error (exit 2), like `destroy` without
  `--force`.
- An interrupted `up`, `recreate`, or `destroy` still appends its event to
  `events.jsonl`, so the audit trail shows what the signal cut short.
- `barn logs --source events` rejects a node argument instead of silently
  returning the deployment-wide log under that name.
- Combined verbose shorthands (`-vv`, `-nv`) enable diagnostics.
- Structured failure payloads keep the real reason for usage errors that were
  previously written straight to stderr.
- Verbose diagnostics redact credentials and query strings from source URLs.
- `barn-hosts-helper --help` exits 0; its non-root and positional-argument
  tests no longer pass for the wrong reason.

### Changed

- Marker-owned guest `/etc/hosts` rows now use deployment terminology; the
  0.1.0 marker remains cleanup-only compatibility through the documented
  migration window.
- Inventory validation and migration diagnostics now consistently call the
  single owner-scoped state a deployment rather than a project.
- The post-`up` reminder to run `barn hosts install --yes` is printed as a
  warning line.
- Ambiguous `barn ssh`/`barn exec` invocations without `--` now warn once
  when the first token is treated as a remote command; the existing
  compatibility grammar and exit status remain unchanged.
- Installer and development builds retain at most three verified release
  directories by default; set `BARN_INSTALL_KEEP=N` to choose another bound
  or `BARN_INSTALL_KEEP=0` to disable pruning.
- The presentation environment variables `BARN_OUTPUT` and `BARN_VERBOSE`
  are read directly; Viper and its nine transitive modules are gone from the
  dependency graph and the shipped license inventory.
- Retired the unreachable user-NAT setup branches and four dead APIs.
- Application releases are built and checksummed by GitHub Actions without a
  separate release-signature or provenance bundle; guest-image Catalog
  Minisign verification remains unchanged.

## [0.1.0]

First public, pre-1.0 developer release of the native Go/QEMU runtime for
Pigsty-compatible local labs.

### Added

- One Pigsty-compatible inventory is both the VM specification and the Pigsty
  deployment inventory; there is no second project format.
- One owner-scoped deployment with fixed-IP additive scale-out on macOS and
  Linux, and explicit drift, recreate, and deletion boundaries.
- QMP plus full process identity, atomic state, transaction journals, and
  manifest-scoped host networking, so lifecycle recovery is fail-closed.
- Signed image catalogs with SHA-256 and qcow2 verification, immutable upstream
  fallback, local imports, and bounded cache pruning.
- Static image repositories: a source-controlled `repo.yaml`, a generated
  schema-3 `catalog.json`, immutable artifact names, and
  `barn repo scan/build/verify`.
- The signed public repository at `https://repo.pigsty.cc/barn` is the default
  catalog and artifact mirror; `--repo` and `BARN_REPO` remain explicit
  overrides, and immutable distribution upstreams remain the fallback.
- Image selection by family, channel, exact release, or numeric version prefix,
  so a Pigsty inventory can keep `vm_image: el9` and pick the newest matching
  9.x build with `vm_version`.
- Interrupted image downloads resume from the staged bytes instead of
  restarting, and are bounded by an inactivity watchdog rather than an overall
  deadline, so a slow link finishes rather than failing partway.
- Release assets: four platform archives, amd64/arm64 DEB and RPM packages,
  dependency licenses, SPDX SBOMs, checksums, a Homebrew formula, a user-scoped
  installer, and keyless Sigstore signature and provenance bundles.

### Fixed

- Inventory parsing now rejects duplicate mapping keys, expands YAML merge keys
  with Ansible-compatible precedence, and refuses alias cycles instead of
  silently resolving a different deployment from the same Pigsty inventory.
- Process birth identity is numeric and independent of locale/timezone; matching
  pre-release development state migrates in place, interrupted QEMU starts are
  adopted only from QMP/UUID/pidfile/invocation proof, and failed starts perform
  bounded compensation.
- Selected `status`, `ssh`, `start`, `stop`, and `restart` operations no longer
  fail because an unrelated peer is degraded; whole-deployment operations retain
  full identity auditing.
- The release installer refuses a missing or invalid Sigstore bundle when
  Cosign is available, and explains that pre-1.0 GitHub pre-releases require an
  explicit `BARN_VERSION`.

[0.8.0]: .github/releases/0.8.0.md
[0.7.0]: .github/releases/0.7.0.md
[0.6.0]: .github/releases/0.6.0.md
[0.5.0]: .github/releases/0.5.0.md
[0.4.0]: .github/releases/0.4.0.md
[0.3.0]: .github/releases/0.3.0.md
[0.2.0]: .github/releases/0.2.0.md
[0.1.0]: .github/releases/0.1.0.md
