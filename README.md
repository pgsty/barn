
<h1 align="center">
  <a href="https://barn.pgsty.com/v1.6/">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset=".github/barn-logo-dark.svg">
      <img src=".github/barn-logo.svg" alt="Barn" width="360">
    </picture>
  </a>
</h1>

<p align="center">
  <strong>Bootstrap And Run Nodes</strong><br>
  Native virtual machines for macOS and Linux.
</p>

<p align="center">
  <a href="https://barn.pgsty.com/v1.6/">Website</a> ·
  <a href="https://barn.pgsty.com/v1.6/docs/start/tutorial/">Quick Start</a> ·
  <a href="https://barn.pgsty.com/v1.6/docs/">Documentation</a> ·
  <a href="https://barn.pgsty.com/v1.6/blog/">Blog</a> ·
  <a href="CHANGELOG.md">Changelog</a> ·
  <a href="CONTRIBUTING.md">Contributing</a> ·
  <a href="SECURITY.md">Security</a> ·
  <a href="https://barn.pgsty.com/v1.6/zh/">中文</a>
</p>

<p align="center">
  <a href="https://barn.pgsty.com/v1.6/"><img alt="Website" src="https://img.shields.io/badge/Website-barn.pgsty.com-A9573B"></a>
  <a href="https://github.com/pgsty/barn/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/pgsty/barn/actions/workflows/ci.yml/badge.svg?branch=main"></a>
  <a href="https://github.com/pgsty/barn/releases/latest"><img alt="Latest Barn release" src="https://img.shields.io/github/v/release/pgsty/barn?label=release&amp;color=AF8250"></a>
  <a href="go.mod"><img alt="Go version" src="https://img.shields.io/github/go-mod/go-version/pgsty/barn?logo=go"></a>
  <a href="LICENSE"><img alt="License: Apache 2.0" src="https://img.shields.io/badge/license-Apache--2.0-344F60"></a>
</p>


## What is Barn?

Barn creates local virtual machines for development and testing:

- **Linux labs on macOS and Linux.** Describe nodes in one Ansible-compatible
  YAML inventory. Barn starts QEMU VMs with fixed IPs,
  SSH access, and test data disks. Use the same inventory with
  [Pigsty](https://github.com/pgsty/pigsty) to deploy PostgreSQL and other services.
- **macOS machines on Apple Silicon.** `barn mac` creates named macOS 27 VMs
  with a native desktop, SSH, shared folders, and text clipboard sharing.
  Each machine has its own disk, credentials, and private subnet.

Linux uses QEMU with HVF on macOS or KVM on Linux for native guests, and TCG
software emulation for a different guest architecture. Mac guests use Apple's
Virtualization framework. Barn runs on your hardware and works independently
of Pigsty.

**Barn 1.6.0** adds `barn ps` to list Linux guests across the current
user's Barn homes. Use `barn nuke --ask` to review which deployments and
persistent disks a global cleanup would remove.
[1.6.0 upgrade notes](.github/releases/1.6.0.md)

The [1.7.0 preview](.github/releases/1.7.0.md) on `main` adds live disk
snapshots, automatic guest clock checks and Linux storage accounting.
The installers below still select the published stable version.

## Install

The download installer selects the [latest published stable release](https://github.com/pgsty/barn/releases/latest).

**macOS — Homebrew**

```bash
brew install pgsty/infra/barn
barn version
```

**Linux — download installer**

The installer selects the native arm64 or amd64 archive, verifies it, and
installs into `~/.local/bin` without sudo:

```bash
curl -fLO https://github.com/pgsty/barn/releases/latest/download/install.sh
bash install.sh
export PATH="$HOME/.local/bin:$PATH"
barn version
```

Add the PATH line to your shell configuration when using the download installer.
Set `BARN_VERSION=1.6.0` to pin a version.
DEB/RPM packages and manual archives are also available; see
[installation](https://barn.pgsty.com/v1.6/docs/start/installation/) for requirements
and upgrades.

## Start a Linux lab

```bash
barn up -I d13
barn ssh
```

On a first interactive run, with no inventory or existing deployment, `up`
creates a one-node `barn.yml`, prepares host dependencies and networking,
downloads the selected image, verifies it, and waits for SSH. It shows the
host changes and asks once before applying them; sudo may still ask for your
password. Without a terminal, run `barn setup --yes` first. Run `exit` to return
from the guest to your host.

New labs default to Debian 13 (`d13:stable`) on the host architecture.
The explicit `-I d13` above also selects Debian 13 on Barn 1.4.0. To save the
choice in a new inventory before booting, run `barn init -I d13`. Existing
labs reuse their recorded default for hosts that omit `vm_image`.

The default VM has 1 vCPU and 2 GiB of memory, a 64 GiB root disk, and a
128 GiB test disk at `/data`. Disk files grow as data is written. When upgrading
from 1.1.0, set `vm_cpu: 2` and `vm_mem: 4GiB` explicitly in the inventory to
retain its earlier defaults, and inspect `barn plan` before changing resources.

To choose the configuration before booting, use `barn init` and edit the file.
`barn init full` generates four nodes. Use `--image` to write one image
reference into `all.vars` for every generated node; aliases, channels, and
version selectors are accepted, and the image is downloaded later by the
normal catalog-backed lifecycle flow:

```bash
barn init full --image d13 -o lab.yml
```

`--image` also has the short form `-I`. To override an existing inventory for
one invocation, use `barn up -I d13`. The override replaces `vm_image` and
`vm_version` for the selected nodes. The inventory is not rewritten; set
`vm_image` there and remove any superseded `vm_version` to keep the choice.
Shorthand aliases also select the latest family (`e`/`el`/`rocky` → `el10`,
`u`/`ubuntu` → `u26`, `d`/`debian` → `d13`) and optional architecture suffix
(`a` for `arm64`, `x`/`i` for `amd64`, such as `-I el10a` or `-I d13x`).

Use `--arch/-A` to override the deployment's `vm_arch`. Accepted values are
`amd64` (`x86_64`, `x64`), `arm64` (`aarch64`, `a64`), and `native`; an
explicit `-A` or `BARN_ARCH` value (including `native`) that conflicts with
an architecture-suffixed image alias returns an error.
For example, Apple Silicon can run an amd64 Linux guest through QEMU TCG:

```bash
barn plan -I d13 -A amd64
barn up -I d13x
```

Cross-architecture guests are slower than native guests; use them for
compatibility testing, not performance measurements. All nodes in one
deployment share the guest architecture. To keep it, set `vm_arch` in
`all.vars`. `plan`, `reload`, `recreate`, and `resize` accept the same overrides.
Changing an existing VM's image or architecture still requires `recreate`;
`up` reports the change without replacing its disks.

These flags also work throughout configuration and image preparation:

| Command | Image | Architecture | Effect |
| --- | --- | --- | --- |
| `init`, `setup <template>` | `-I` | `-A` | Write `vm_image`/`vm_arch` into a generated inventory |
| `validate` | `-I` | `-A` | Validate the inventory with temporary overrides |
| `image info`, `image pull` | Positional image reference | `-A` | Select the target artifact; legacy `-a` still works |
| `image import --name local-…` | Positional file path | `-A` | Record the imported image's guest architecture |

For example, `barn init full -I d13 -A amd64` saves both choices, while
`barn validate -f pigsty.yml -I d13 -A arm64` only checks them. Setup's template
flags do not modify existing inventories. On Linux, setup currently installs
native host dependencies; a cross-architecture guest also needs its target
QEMU system emulator and firmware installed. Named image imports default to
the host architecture; pass `-A` for a foreign image, since qcow2 metadata does
not identify the guest CPU.

An existing Pigsty inventory works too:

```bash
barn plan -f pigsty.yml
barn up -f pigsty.yml
```

To change a running VM, edit its `vm_cpu`, `vm_mem`, or `vm_disk` in the
inventory (or pass `-C`, `-M`, `-S`, or `-D`) and apply the change with
`barn resize`. QEMU hot-plugs a CPU or memory increase when the backend
supports it; otherwise Barn briefly stops and starts the same VM, and root
growth expands supported ext4/XFS partitions in place.
The VM UUID, disks, and SSH keys are preserved, and the inventory remains
under your control. The launch-time CPU and memory capacity is a virtual QEMU
limit; it does not pre-allocate the reserved host CPU or RAM:

```bash
vi barn.yml
barn resize meta
```

Barn prepares the machines; installing Pigsty services is a separate step.
Follow the [Linux quick start](https://barn.pgsty.com/v1.6/docs/start/tutorial/).

## Run a macOS VM

macOS guests require Apple Silicon, macOS 27 or later, and `Barn.app`.
The Apple Silicon archive includes the signed, notarized CLI, hosts
helper, and `Barn.app`. Homebrew installs all three and QEMU; `barn mac`
finds its matching native component automatically. No source build or Xcode
installation is needed to run the packaged app:

```bash
barn mac doctor
barn mac up
barn mac open
barn mac ssh
```

The first `up` asks before downloading Apple's restore image, verifies it,
and installs a reusable base. Later machines clone that base with independent
writable disks. Closing the desktop window keeps the VM running.

`barn mac up --no-wait` returns when the VM process starts and may leave first
boot provisioning in progress. Run `barn mac up NAME` again before using SSH
or exec on a newly created machine. `barn mac logs --lines` accepts any
positive line count.

Name another machine with `barn mac up dev --cpu 8 --memory 16G`.
Apple allows two macOS VMs running at a time per Mac, including other tools.
Mac commands keep their state under `~/.barn/mac` and do not read `barn.yml`.
Linux `destroy` and `purge` leave Mac machines intact.

See the [Mac guide](https://barn.pgsty.com/v1.6/docs/start/macos/) for native-component
installation, shared folders, desktop controls, and cleanup.

## Everyday Linux commands

| Task | Command |
|---|---|
| Inspect machines | `barn status` |
| Review inventory changes | `barn plan` |
| Create nodes or finish interrupted setup | `barn up` |
| Run a guest command | `barn exec meta -- hostname` |
| Stop / resume the lab | `barn stop` / `barn start` |
| Change CPU, memory, or root disk | `barn resize meta` |
| Apply another changed VM definition | `barn recreate meta` |
| Delete a VM | `barn destroy meta` |
| Discard the entire Linux lab immediately | `barn purge` |
| Review the lab before discarding it | `barn purge --ask` |
| Inspect available images | `barn image list` |
| Check or sync guest clocks | `barn time status` / `barn time sync` |
| Review automatic clock checks (1.7) | `barn time auto status` |
| Save and verify a node (1.7) | `barn snapshot save baseline meta` / `barn snapshot verify baseline` |
| Inspect disk usage (1.7) | `barn df` / `barn df --details` |
| Diagnose the host | `barn doctor` |

Barn keeps one Linux deployment per user under `~/.barn`. Changing directories
does not create another lab. Removing a host from YAML does not delete its VM;
destruction is explicit. Repeating `up` keeps healthy VMs running and retries
unfinished setup. `--json` and `--yaml` provide structured output for scripts.

With 1.7, `barn snapshot save baseline meta` keeps a running node online.
Here `baseline` is a name you choose. Run `barn stop meta`, review
`barn snapshot restore baseline --dry-run`, then run
`barn snapshot restore baseline` and `barn start meta`. The snapshot
determines which nodes to roll back. Host shares and RAM stay outside
the snapshot. Restoring also rolls back persistent disks after a separate
confirmation. Keep the original VMs and base images.

`purge` deletes all Linux VM root and data disks, including persistent disks,
deployment keys, saved snapshots and state without confirmation. Image caches,
the host network and macOS VMs remain. Add `--ask` to see the nodes and
deletion scope, then answer `y`/`yes` to proceed or `n`/`no` to cancel.
Pressing Enter also cancels.
There are no `--yes`, `-y`, or `--force` options on `purge`.

Node selectors apply changes independently: after editing two nodes, run
`barn plan node-1` and `barn resize node-1` or `barn recreate node-1`, then
repeat for the other node.
Unselected nodes keep their applied configuration, even if omitted from YAML.
Deployment-wide changes such as the network or SSH user require all affected
nodes to be selected together.

For Linux guest source sharing, `vm_shares` accepts relative host paths beside
the inventory file, `~/`, and directory symlinks on Linux and macOS hosts:

```yaml
vm_shares:
  - {host: ./src, guest: /src, readonly: false}
```

The directory must exist and be accessible to the Barn user. Several guests may
share it, including writers. Shares default to read-only; writable shares also
need guest filesystem permissions. The guest kernel must support 9p. A symlinked
inventory resolves relative sources beside its target file.

Common size spellings such as `8G`, `512m`, and `4gib` work in inventories;
`GB` retains its decimal meaning. Node counts follow the available subnet
addresses, and provisioning accepts any positive `--parallel` and `--timeout`.
Local and catalog images with known sizes can exceed 8 GiB, with size and digest
checks applied to the actual image. Directory symlinks, `~/`, and inventory-
relative paths are accepted where the command reads user-selected inputs.

**Use disposable test data.** Recreate replaces root and non-persistent disks.
During guest recovery, Barn initializes blank data disks and resets an ext4 or
XFS filesystem only when the checker reports recognized corruption, including on
a disk marked persistent. Partition tables, unsupported features, and unknown
checker failures leave the data in place with a warning. Persistence controls
retention across destroy/recreate, not backup or recovery of corrupt contents.
See [storage and access](https://barn.pgsty.com/v1.6/docs/start/storage/).

## Documentation and help

- [Guides](https://barn.pgsty.com/v1.6/docs/start/) — installation, daily operations, images, automation, and troubleshooting.
- [Command reference](https://barn.pgsty.com/v1.6/docs/reference/commands/) — every Linux and Mac command, its options, defaults, and examples.
- [Reference](https://barn.pgsty.com/v1.6/docs/reference/) — configuration, output, image catalogs, and exit codes.
- [Platforms and limits](https://barn.pgsty.com/v1.6/docs/about/status/) — host requirements and guest restrictions.
- [1.6.0 release notes](.github/releases/1.6.0.md) — changes and upgrade instructions from 1.5.0.
- [Design and validation history](https://barn.pgsty.com/v1.6/blog/design/) — design decisions, implementation boundaries, and dated acceptance records.
- [Issues](https://github.com/pgsty/barn/issues) — bug reports and feature requests; use the [security policy](SECURITY.md) for vulnerabilities.

Use `barn --help` or `barn <command> --help` for the options in your installed version.

## Use with an AI agent

Barn publishes an [agent skill](https://barn.pgsty.com/v1.6/skill.md) that teaches
Claude Code, Codex, and other coding agents to create, use, and clean up Barn
VMs. Paste this prompt into the agent and fill in the last line:

```text
Use Barn to run virtual machines on this computer, following the Barn skill: https://barn.pgsty.com/v1.6/skill.md
Check commands and configuration against the Barn docs (https://barn.pgsty.com/v1.6/docs/). Use Debian 13 (d13) unless I say otherwise.
What I need: [purpose, nodes and sizes, OS and architecture, working directory, Pigsty or not, macOS VMs…]
```

To load the skill in every session, see
[Use Barn with an AI agent](https://barn.pgsty.com/v1.6/docs/start/agent/).

## Contribute

```bash
make build     # build the CLI and matching hosts helper into ./bin
make test      # unit tests
make check     # complete source checks
```

`make mac-build` builds the native Mac bundle with Xcode 27 on Apple Silicon.
See [CONTRIBUTING.md](CONTRIBUTING.md) for the development workflow, design rules,
and release tooling. Documentation lives in [barn.pgsty.com](https://github.com/pgsty/barn.pgsty.com).

## License

Barn is licensed under [Apache-2.0](LICENSE). Archives and packages include
the license texts for their Go dependencies.
