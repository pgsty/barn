# Contributing to Barn

## Before you start

Barn keeps a small, focused product model. Contributions to the Linux
deployment path should preserve these design choices:

- **Exactly one deployment per user.** No projects, no leases, no workspaces.
- **One inventory format.** A Pigsty-compatible Ansible inventory is the only
  configuration. `barn.yml` is preferred over `pigsty.yml` only as a filename.
- **The `vm_*` namespace is strict.** An unknown `vm_*` key is a hard error.
  Barn also reads the documented Pigsty identity and network fields; all
  other inventory fields remain opaque.
- **Absence never destroys.** Removing a host from the inventory does not delete
  a machine. Destruction is explicit. `destroy` and `recreate` require confirmation;
  `--yes`/`--force` skips it. `purge` is an explicit no-prompt disposal command
  on terminals and in scripts. Only `purge --ask` displays the scope and asks
  for `y`/`yes`; it has no confirmation-bypass flags.
- **One helper binary.** Privileged work goes through `barn-hosts-helper` or
  the reviewed network plan, and nowhere else.

The independent `barn mac` command manages named macOS machines without
reading the Linux inventory, and runs entirely as the invoking user: each
machine's network lives inside its own runner process. Keep it that way; see
[the Mac guide](https://barn.pgsty.com/v1.5/docs/start/macos/).

Open an issue before a large change so we can agree on the shape first.

## Test-lab recovery

Barn is a development tool for compilation and testing. Accept ordinary user
paths, including symlinks, spaces, and inventory-relative share sources. Check
the resolved object's type and actual access instead of imposing ownership or
path-spelling rules on read inputs and shared source trees. Multiple guests may
read or write the same tree; users choose the workflow and coordinate writes.
Explicit node operations apply only selected changes and retain applied peers.

Optimize ordinary failures for a usable lab. Keep management SSH and instance
identity as the readiness boundary; retry unfinished guest setup through `up`,
without a separate repair command. Healthy stages and running VMs stay intact.
Barn data disks contain disposable test data: reuse working filesystems and
reset unusable ones to the configured filesystem, reporting discarded data.
This also applies to persistent disks; persistence controls destroy/recreate,
not retention of corrupt contents. Missing devices, failed probes, busy mounts,
host I/O failures, unsupported filesystem features, and unknown checker failures
are not proof of filesystem damage. Require recognized corruption diagnostics
before resetting a recognized filesystem. Do not reset those
or change root disks, host shares, or unrelated devices as a recovery action.
Continue independent work and state exactly which features remain unavailable.

## Development loop

Use Go 1.27.5. To reproduce the version stamp on the `v1.5.0` checkout, run
`BARN_VERSION=1.5.0 make build`. Unstamped development builds report
`dev`; formal release versions come from the Git tag.

```bash
make build     # build ./bin/barn and ./bin/barn-hosts-helper
make test      # unit tests
make race      # race detector
make check     # everything CI runs, before you push
```

`make check` runs module verification, shell syntax checks, unit and race tests,
`go vet`, Staticcheck, four-target dead-code intersection, errcheck,
`govulncheck`, cross-compilation for all four supported targets, the
image-pipeline boundary tests, installer tests, maintenance ownership, and the
dependency-license inventory. It must
pass before a pull request is ready.

The Intel Mac CI job builds the CLI and hosts helper on `macos-15-intel`
and checks that both executables start. Intel Mac coverage is limited to
build and startup checks; the platform remains Tier 2.

The toolchain is pinned in `packaging/toolchain.env` and CI asserts the exact
versions, so install those versions locally:

```bash
go install honnef.co/go/tools/cmd/staticcheck@v0.8.2
go install golang.org/x/tools/cmd/deadcode@v0.53.0
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0
go install golang.org/x/vuln/cmd/govulncheck@v1.10.0
```

Changes under `tools/`, `packaging/`, `.goreleaser.yaml`, or the `Makefile` also
run the `packaging` workflow, which builds and verifies a complete snapshot
release. Run it locally with `make release-snapshot` if you have GoReleaser,
nFPM, and Syft at the pinned versions.

## Maintenance and release tools

The release owner signs the original bytes of `catalog.json` and `checksums.txt`
with one ML-DSA-87 key. Use OpenSSL 3.5 or later with ML-DSA support on the signing
machine. The passphrase-free private PEM lives at `~/.config/barn/signing/official.pem`
(file mode 0600, directory mode 0700). Keep a second copy on an encrypted offline
volume. The CLI embeds the public PEM at `internal/image/official-key.pem`.
The [maintainer key instructions](https://barn.pgsty.com/v1.5/docs/reference/repository-signing/#maintainer-key)
cover initial generation, fingerprints, backup and restore.

Generate the two catalog sidecars from the same bytes. `packaging/official-sign.sh`
writes `catalog.json.sig` and verifies it against the public PEM. The legacy
`tools/catalogsign` Make targets continue to produce `catalog.json.minisig`
for installed 1.4 clients. The legacy tool reads its private key password from
`CATALOGSIGN_PASSWORD`. `tools/catalogexport` exports the exact embedded bytes.

`make catalog-check` (`tools/catalogcheck`) is the online pre-release gate.
It activates each official mirror's signed catalog in a fresh temporary data
root, compares it with the embedded catalog, and verifies the Barn 1.4.0
Minisign sidecar against those same bytes. It also checks every stable
artifact's HTTP availability and byte count. Formal native builds and
the local/CI release paths run this before building release assets. Use
`go run ./tools/catalogcheck -verify-bytes` to also stream and hash all stable
artifacts from both mirrors without retaining downloads. If the catalog has
changed, verify it first, then synchronize the embedded JSON, revision, date,
and repository source; never bypass the gate to ship removed image references.

```bash
make catalog-export CATALOG_OUTPUT=./out/catalog.json
./packaging/official-sign.sh sign /absolute/catalog.json "$HOME/.config/barn/signing/official.pem"
make catalog-sign CATALOG_KEY=/absolute/private/legacy.key CATALOG_FILE=/absolute/catalog.json
```

For a CLI release, start with reviewed build output or a verified copy of the
draft assets. `packaging/sign-release.sh` checks every asset against the draft
manifest, then writes the final `release.json`, SHA-256 `checksums.txt` and
`checksums.txt.sig` to a new directory. The draft records `signed: false`
and the final metadata records `signed: true`. Upload the three files together.
The publish command downloads the staged assets and verifies the signature,
complete inventory and digests before making the draft public.

```bash
./packaging/sign-release.sh /absolute/release "$HOME/.config/barn/signing/official.pem" /absolute/signed
gh release upload "$tag" /absolute/signed/{release.json,checksums.txt,checksums.txt.sig} --repo pgsty/barn --clobber
make release-publish RELEASE_TAG="$tag"
```

The native macOS guest app is built on macOS 27 and attached to the ordinary
Darwin arm64 archive before its SBOM/checksums are finalized. Formal releases
require the signed, notarized payload. With no Apple signing secrets configured,
the tag workflow skips automatic release creation; a partial set fails, and a
complete set requires a successful Mac build. The local release path requires
the same verified payload. See the [Mac release handbook](https://barn.pgsty.com/v1.5/docs/about/mac-release/).
`make mac-native-test` covers the native components, and
`tests/mac-release-test.py` exercises payload boundaries as part of
`make install-test`.

`packaging/image-pipeline/build-official.py --list` shows the fixed ten-image
candidate matrix. A build requires explicit source, package-cache, and output
directories; it refuses to replace an existing bundle. After all architecture
builds are copied to one host, repeat `--assemble-from` for each bundle root to
create a new unsigned candidate repository and run `barn repo build/verify`.
The command never edits `packaging/image-repository/repo.yaml`, signs a catalog,
or publishes files; those remain separate owner-controlled promotion gates.

The Debian 12/13 recipe installs digest-locked XFS packages and generates
`en_US.UTF-8`, while retaining `C.UTF-8` as the default. Both locale properties
are checked in the guest and in the returned normalization marker. This is part
of the recipe, including future base-image refreshes; do not apply it only to a
published binary. The catalog's Ubuntu 22.04/24.04/26.04 entries also use
offline-normalized images with the `dba` account, UID/GID 88, both locale
checks, and the upstream XFS tools retained and verified. Their provenance is
recorded in `internal/image/default-catalog.json`; they are built directly
through `pipeline.py`, outside the ten-image `build-official.py` matrix.
The Rocky 10 recipe installs signed, digest-locked `kernel-modules` and
`kernel-modules-extra` for the image's installed kernel. It checks the RPM
release and architecture before installation and verifies Docker's bridge,
iptables and overlay modules afterward. Offline customization must inspect
`kernel-core`, since `uname` would identify the appliance kernel. Native
acceptance must also exercise Docker's default firewall backend and networking.
Deployment-specific configuration still runs through cloud-init.
Refreshes use new versioned filenames, retain older catalog versions and cached
images referenced by deployments, and calculate catalog hashes from the final
artifact after customization. Promote only after native startup and SSH checks
for each changed architecture; Debian checks also cover both locales and XFS.

The maintenance inventory below names files whose owner is otherwise indirect.
`make maintenance-check` fails when a new file under `tools/` or `packaging/`
has no Make, workflow, or inventory reference.

- GoReleaser hooks: `packaging/goreleaser-package-sbom.sh`,
  `packaging/goreleaser-package-stage.sh`, and `packaging/goreleaser-sbom.sh`.
- Archive/package composition: `packaging/binary-format.sh`,
  `packaging/common.sh`, `packaging/payload-inventory.sh`,
  `packaging/render-homebrew.sh`,
  `packaging/homebrew/barn.rb.tmpl`, `packaging/install.sh`, and
  `packaging/nfpm.yaml`.
- Native Mac composition: `packaging/mac-release.py`, `packaging/build-mac.sh`,
  `packaging/build-mac-app.sh`, and `packaging/install-mac-app.sh`.
- Image construction: `packaging/image-pipeline/build.sh`,
  `packaging/image-pipeline/build-official.py`,
  `packaging/image-pipeline/normalize-guest.sh`,
  `packaging/image-pipeline/official-v1.json`,
  `packaging/image-pipeline/pipeline.py`,
  `packaging/image-pipeline/recipe-v1.json`, and
  `packaging/image-pipeline/.gitignore`.
- Repository fixture: `packaging/image-repository/repo.yaml`.

## House style

The code aims to read as one voice. Match what is already there.

- **Comments explain why, never what.** If a comment restates the code, delete
  it. If a line looks arbitrary, the comment says what would break otherwise.
- **Names are words, not abbreviations.** `resolved`, `candidate`, `imageRecord`
  — not `res`, `c`, `img`.
- **Errors follow one shape.** See [Errors](#errors).
- **No map iteration reaching output.** Sort keys. Identical input must produce
  identical output and identical errors.
- **Protect concrete boundaries.** Verify digests, process identity before
  signalling, and ownership of Barn-managed state and private keys. Preserve
  no-overwrite and explicit-destruction rules. Do not apply these ownership
  requirements to ordinary user-selected input files or shared source trees.
- **No compatibility shims for formats that were never released.** Barn reads
  exactly one catalog schema and one inventory format.

## Errors

Every failure a user sees passes through one renderer: `error: <message>`, the
failing program's stderr tail, and an optional `next:` line. Keep messages in
that shape:

1. Lowercase, no final period, one line. Extra context goes in `next`, never
   after `\n\n`.
2. Name the object, then the problem: `inventory barn.yml: …`,
   `node meta: …`. Quote user-typed values with `%q`; print paths bare.
3. Give a next action only when there is one real thing to do, via
   `failure.New(...).Then(...)` or `failure.WithNext`. A destructive next action
   says what it deletes.
4. Never surface a bare OS or exec error. Say what Barn was doing, in the
   user's words; turn not-found, lookup, and deadline errors into sentences.
5. Wrap external command failures with `%w`. `execx.CommandError` already names
   the program and carries its stderr; do not restate either.
6. Classify with `internal/failure` where the fact is known. The exit code, the
   JSON `error`, and hints depend on error identity, never on message text.
7. Unclassified is `runtime`. `integrity` means a verified digest, identity, or
   ownership did not match — nothing else.
8. Use the documentation's words: inventory, node, deployment, Barn network.
   Never show private, v1, manifest, contract, proof, or check codes.
9. Say "will not X: reason" or state the problem; do not write "refuse X".
10. Anything that waits longer than a second says what it is waiting for.

`cmd/barn/error_contract_test.go` pins the exit code, JSON, and text of the
common failures; change it together with the message.

## Tests

- A bug fix comes with a test that fails before it and passes after.
- Tests must not depend on the machine they run on: no hardcoded UIDs, home
  directories, network access, or the presence of a specific QEMU build. Skip
  cleanly when an external tool is genuinely required.
- Prefer testing the contract over the implementation. Assert the behaviour a
  user or a script would observe.

## Naming and state

Use `barn`, `Barn`, `BARN_*`, `barn_version`, and Barn-owned paths
throughout code, packages, and documentation. Keep interfaces simple and use
one current format; do not introduce migration shims for development builds.

Naming changes must preserve release notes, design rationale, and validation
records. Update names in those documents and retain their original dates,
versions, measurements, and limitations. Keep superseded designs accessible
through the [documentation history](https://barn.pgsty.com/v1.5/docs/about/history/).

## Release checklist

- Check that generated assets, module paths, package names, scripts and current
  documentation consistently use Barn; inspect any old-name match individually.
- Never republish an image Catalog revision with different bytes. The embedded
  default and public `catalog.json` must be byte-identical at the same revision;
  same-revision differences are rejected as signed equivocation.

For a new version, move the current changes from `Unreleased` into a dated
Changelog section, update README installation links, and add an English-only
release note without a top-level heading at `.github/releases/<version>.md`.
Publish the matching bilingual documentation after the application assets are public.

Before tagging, require source CI to pass the release commit and a packaging
snapshot to pass the latest packaging changes. Push `v<version>` to run the tag
workflow. It verifies the final assets
and creates a draft. Sign the checksum manifest and use `make release-publish`, then verify
anonymous downloads and the installer. Versions below 1.0.0 and versions
with a prerelease suffix are GitHub pre-releases and need an explicit
`BARN_VERSION`; stable releases are marked latest.

## Commits and pull requests

- One logical change per commit, with a subject in the imperative mood:
  `fix: reconcile SSH config across lifecycle`.
- Explain the reasoning in the body when it is not obvious from the diff.
- Note user-visible changes in `CHANGELOG.md` under `Unreleased`.

## Security issues

Do not open a public issue. Follow [SECURITY.md](SECURITY.md).

## License

Contributions are accepted under the Apache-2.0 license that covers this
repository.
