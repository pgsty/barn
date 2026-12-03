package image

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/disk"
	"github.com/pgsty/barn/internal/execx"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/lock"
	"github.com/pgsty/barn/internal/naming"
	"go.yaml.in/yaml/v4"
)

const (
	RepoSchema      = 1
	RepoFilename    = "repo.yaml"
	RepoImagesDir   = "images"
	MaxRepoSpecSize = 4 << 20
)

type RepoVariant struct {
	File     string `yaml:"file,omitempty"`
	Upstream string `yaml:"upstream,omitempty"`
	// SourceUser is the distribution image's original guest login identity.
	// It records normalization/import provenance; Barn provisions and uses
	// the deployment SSH user separately.
	SourceUser string `yaml:"source_user,omitempty"`
	Boot       string `yaml:"boot,omitempty"`
	Status     string `yaml:"status,omitempty"`
	Provenance string `yaml:"provenance,omitempty"`
}

type RepoVersion struct {
	Status     string                 `yaml:"status,omitempty"`
	Provenance string                 `yaml:"provenance,omitempty"`
	Variants   map[string]RepoVariant `yaml:"variants"`
}

type RepoImage struct {
	Aliases  []string               `yaml:"aliases,omitempty"`
	Boot     string                 `yaml:"boot,omitempty"`
	Channels map[string]string      `yaml:"channels"`
	Versions map[string]RepoVersion `yaml:"versions"`
}

type RepoSpec struct {
	Schema   int                  `yaml:"schema"`
	Revision uint64               `yaml:"revision,omitempty"`
	Defaults CatalogDefaults      `yaml:"defaults"`
	Images   map[string]RepoImage `yaml:"images"`
}

type RepoScanReport struct {
	Root      string   `json:"root"`
	Tracked   []string `json:"tracked"`
	Missing   []string `json:"missing"`
	Untracked []string `json:"untracked"`
	Unsafe    []string `json:"unsafe"`
}

type RepoBuildResult struct {
	Catalog Catalog        `json:"catalog"`
	Path    string         `json:"path"`
	Bytes   int            `json:"bytes"`
	Scan    RepoScanReport `json:"scan"`
}

type RepoBuilder struct {
	QEMUImg  string
	Runner   execx.Runner
	Progress activity.Reporter
}

func canonicalArtifactName(image, version, arch string) string {
	return image + "-" + version + "-" + arch + ".qcow2"
}

func repoVariantFilename(image, version, arch string, variant RepoVariant) (string, error) {
	filename := strings.TrimSpace(variant.File)
	if filename == "" {
		filename = canonicalArtifactName(image, version, arch)
	}
	if filepath.Base(filename) != filename || !repositoryFilename.MatchString(filename) {
		return "", fmt.Errorf("variant file %q must be a safe qcow2 basename", filename)
	}
	return filename, nil
}

// parseArtifactName splits a canonical <name>-<version>-<arch>.qcow2 file
// name from the end: the version therefore never contains a hyphen, while
// the image name may.
func parseArtifactName(filename string) (image, version, arch string, ok bool) {
	if !repositoryFilename.MatchString(filename) {
		return "", "", "", false
	}
	stem := strings.TrimSuffix(filename, ".qcow2")
	cut := strings.LastIndex(stem, "-")
	if cut <= 0 {
		return "", "", "", false
	}
	stem, arch = stem[:cut], stem[cut+1:]
	cut = strings.LastIndex(stem, "-")
	if cut <= 0 || (arch != "amd64" && arch != "arm64") {
		return "", "", "", false
	}
	image, version = stem[:cut], stem[cut+1:]
	if !catalogName.MatchString(image) || reservedLocalNamespace(image) || !releaseName.MatchString(version) {
		return "", "", "", false
	}
	return image, version, arch, true
}

// inferRepoSpec derives a repository from images/ alone, the way createrepo
// reads packages: each <name>-<version>-<arch>.qcow2 is a variant, stable
// points at an image's highest version, boot is UEFI, and the owner who
// publishes the image marks it supported.
func inferRepoSpec(root string) (RepoSpec, error) {
	entries, err := os.ReadDir(filepath.Join(root, RepoImagesDir))
	if err != nil {
		return RepoSpec{}, fmt.Errorf("repository images path must resolve to an existing directory: %w", err)
	}
	spec := RepoSpec{Schema: RepoSchema, Images: make(map[string]RepoImage)}
	for _, entry := range entries {
		name, version, arch, ok := parseArtifactName(entry.Name())
		if !ok || !entry.Type().IsRegular() {
			continue
		}
		record, exists := spec.Images[name]
		if !exists {
			record = RepoImage{Channels: map[string]string{}, Versions: map[string]RepoVersion{}}
		}
		release, exists := record.Versions[version]
		if !exists {
			release = RepoVersion{Status: "supported", Variants: map[string]RepoVariant{}}
		}
		release.Variants[arch] = RepoVariant{}
		record.Versions[version] = release
		spec.Images[name] = record
	}
	if len(spec.Images) == 0 {
		return RepoSpec{}, fmt.Errorf("%s has no images named <name>-<version>-<arch>.qcow2", filepath.Join(root, RepoImagesDir))
	}
	for name, record := range spec.Images {
		highest := ""
		for _, version := range sortedKeys(record.Versions) {
			if highest == "" || compareCachedReleases(version, highest) > 0 {
				highest = version
			}
		}
		record.Channels["stable"] = highest
		spec.Images[name] = record
	}
	spec.Defaults = CatalogDefaults{Image: sortedKeys(spec.Images)[0], Channel: "stable", Arch: "native", Boot: "uefi"}
	return spec, spec.Validate()
}

func readRepoSpec(root string) (RepoSpec, error) {
	if root == "" || !filepath.IsAbs(root) {
		return RepoSpec{}, errors.New("repository root must be an absolute directory")
	}
	rootInfo, err := os.Stat(root)
	if err != nil || !rootInfo.IsDir() {
		return RepoSpec{}, fmt.Errorf("repository root must resolve to an existing directory: %s", root)
	}
	pathname := filepath.Join(root, RepoFilename)
	if _, err := os.Lstat(pathname); errors.Is(err, os.ErrNotExist) {
		return inferRepoSpec(root)
	}
	info, err := os.Stat(pathname)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > MaxRepoSpecSize {
		return RepoSpec{}, fmt.Errorf("%s must resolve to a regular file no larger than %d bytes", pathname, MaxRepoSpecSize)
	}
	handle, err := os.Open(pathname)
	if err != nil {
		return RepoSpec{}, err
	}
	defer func() { _ = handle.Close() }()
	data, err := io.ReadAll(io.LimitReader(handle, MaxRepoSpecSize+1))
	if err != nil {
		return RepoSpec{}, err
	}
	if len(data) > MaxRepoSpecSize {
		return RepoSpec{}, fmt.Errorf("%s exceeds %d bytes", pathname, MaxRepoSpecSize)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var spec RepoSpec
	if err := decoder.Decode(&spec); err != nil {
		return RepoSpec{}, fmt.Errorf("decode strict %s: %w", RepoFilename, err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return RepoSpec{}, errors.New("repo.yaml contains multiple YAML documents or trailing data")
	}
	if err := spec.Validate(); err != nil {
		return RepoSpec{}, err
	}
	return spec, nil
}

func (s RepoSpec) Validate() error {
	if s.Schema != RepoSchema || len(s.Images) == 0 {
		return errors.New("repo.yaml schema/images are invalid")
	}
	if !catalogName.MatchString(s.Defaults.Image) || !channelName.MatchString(s.Defaults.Channel) || s.Defaults.Arch != "native" || !validBoot(s.Defaults.Boot) {
		return errors.New("repo.yaml defaults must specify image, channel, native arch, and bios|uefi boot")
	}
	if _, ok := s.Images[s.Defaults.Image]; !ok {
		return fmt.Errorf("repo.yaml default image %q does not exist", s.Defaults.Image)
	}
	names := make(map[string]struct{})
	for _, name := range sortedKeys(s.Images) {
		if !catalogName.MatchString(name) || reservedLocalNamespace(name) {
			return fmt.Errorf("invalid or reserved repository image %q", name)
		}
		names[name] = struct{}{}
	}
	for _, name := range sortedKeys(s.Images) {
		imageRecord := s.Images[name]
		if imageRecord.Boot != "" && !validBoot(imageRecord.Boot) {
			return fmt.Errorf("image %s has invalid boot mode %q", name, imageRecord.Boot)
		}
		if len(imageRecord.Channels) == 0 || len(imageRecord.Versions) == 0 {
			return fmt.Errorf("image %s requires channels and versions", name)
		}
		for _, alias := range imageRecord.Aliases {
			if !catalogName.MatchString(alias) || reservedLocalNamespace(alias) {
				return fmt.Errorf("image %s has invalid or reserved alias %q", name, alias)
			}
			if _, duplicate := names[alias]; duplicate {
				return fmt.Errorf("duplicate repository image name/alias %q", alias)
			}
			names[alias] = struct{}{}
		}
		for _, channel := range sortedKeys(imageRecord.Channels) {
			version := imageRecord.Channels[channel]
			if !channelName.MatchString(channel) || !releaseName.MatchString(version) {
				return fmt.Errorf("image %s has invalid channel mapping %q -> %q", name, channel, version)
			}
			if _, ok := imageRecord.Versions[version]; !ok {
				return fmt.Errorf("image %s channel %s targets missing version %s", name, channel, version)
			}
		}
		if _, ok := imageRecord.Channels[s.Defaults.Channel]; !ok {
			return fmt.Errorf("image %s has no default channel %s", name, s.Defaults.Channel)
		}
		for _, versionName := range sortedKeys(imageRecord.Versions) {
			version := imageRecord.Versions[versionName]
			if !releaseName.MatchString(versionName) || len(version.Variants) == 0 {
				return fmt.Errorf("image %s has invalid version %q", name, versionName)
			}
			if version.Status != "" && !validStatus(version.Status) {
				return fmt.Errorf("image %s version %s has invalid status %q", name, versionName, version.Status)
			}
			for _, arch := range sortedKeys(version.Variants) {
				variant := version.Variants[arch]
				if arch != "amd64" && arch != "arm64" {
					return fmt.Errorf("image %s version %s has invalid architecture %s", name, versionName, arch)
				}
				if _, err := repoVariantFilename(name, versionName, arch, variant); err != nil {
					return err
				}
				if variant.Boot != "" && !validBoot(variant.Boot) {
					return fmt.Errorf("image %s version %s/%s has invalid boot %q", name, versionName, arch, variant.Boot)
				}
				if variant.Status != "" && !validStatus(variant.Status) {
					return fmt.Errorf("image %s version %s/%s has invalid status %q", name, versionName, arch, variant.Status)
				}
				if variant.SourceUser != "" && !naming.ValidUsername(variant.SourceUser) {
					return fmt.Errorf("image %s version %s/%s has invalid source user %q", name, versionName, arch, variant.SourceUser)
				}
				if err := validateUpstream(variant.Upstream); err != nil {
					return fmt.Errorf("image %s version %s/%s %w", name, versionName, arch, err)
				}
			}
		}
	}
	return nil
}

func expectedRepoFiles(spec RepoSpec) (map[string]string, error) {
	result := make(map[string]string)
	for _, imageName := range sortedKeys(spec.Images) {
		imageRecord := spec.Images[imageName]
		for _, versionName := range sortedKeys(imageRecord.Versions) {
			version := imageRecord.Versions[versionName]
			for _, arch := range sortedKeys(version.Variants) {
				variant := version.Variants[arch]
				filename, err := repoVariantFilename(imageName, versionName, arch, variant)
				if err != nil {
					return nil, err
				}
				if prior, duplicate := result[filename]; duplicate {
					return nil, fmt.Errorf("artifact %s is referenced by both %s and %s/%s/%s", filename, prior, imageName, versionName, arch)
				}
				result[filename] = imageName + "/" + versionName + "/" + arch
			}
		}
	}
	return result, nil
}

func ScanRepository(root string) (RepoScanReport, error) {
	root, err := resolveRepositoryRoot(root)
	if err != nil {
		return RepoScanReport{}, err
	}
	spec, err := readRepoSpec(root)
	if err != nil {
		return RepoScanReport{}, err
	}
	return scanRepository(root, spec)
}

func scanRepository(root string, spec RepoSpec) (RepoScanReport, error) {
	expected, err := expectedRepoFiles(spec)
	if err != nil {
		return RepoScanReport{}, err
	}
	report := RepoScanReport{Root: root, Tracked: []string{}, Missing: []string{}, Untracked: []string{}, Unsafe: []string{}}
	imagesRoot := filepath.Join(root, RepoImagesDir)
	imagesInfo, err := os.Stat(imagesRoot)
	if err != nil || !imagesInfo.IsDir() {
		return RepoScanReport{}, fmt.Errorf("repository images path must resolve to an existing directory: %s", imagesRoot)
	}
	entries, err := os.ReadDir(imagesRoot)
	if err != nil {
		return RepoScanReport{}, fmt.Errorf("read repository images: %w", err)
	}
	seen := make(map[string]struct{})
	for _, entry := range entries {
		name := entry.Name()
		pathname := filepath.Join(imagesRoot, name)
		info, statErr := os.Lstat(pathname)
		if statErr != nil || !info.Mode().IsRegular() || !repositoryFilename.MatchString(name) {
			report.Unsafe = append(report.Unsafe, name)
			continue
		}
		if _, ok := expected[name]; ok {
			report.Tracked = append(report.Tracked, name)
			seen[name] = struct{}{}
		} else {
			report.Untracked = append(report.Untracked, name)
		}
	}
	for name := range expected {
		if _, ok := seen[name]; !ok {
			report.Missing = append(report.Missing, name)
		}
	}
	sort.Strings(report.Tracked)
	sort.Strings(report.Missing)
	sort.Strings(report.Untracked)
	sort.Strings(report.Unsafe)
	return report, nil
}

func (b RepoBuilder) validate() error {
	if b.QEMUImg == "" || b.Runner == nil {
		return errors.New("repository builder requires qemu-img and a bounded runner")
	}
	return nil
}

func (b RepoBuilder) materialize(ctx context.Context, root string, published []byte) (_ Catalog, _ []byte, _ RepoScanReport, returnErr error) {
	active := "catalog.json"
	report := func(name, state, message string, done bool) {
		b.Progress.Report(activity.Event{Phase: "repo", Item: name, State: state, Message: message, Done: done})
	}
	defer func() {
		if returnErr != nil {
			state := "failed"
			if errors.Is(returnErr, context.Canceled) {
				state = "cancelled"
			}
			report(active, state, returnErr.Error(), true)
		}
	}()
	report(active, "checking", "reading repository and scanning artifacts", false)
	if err := b.validate(); err != nil {
		return Catalog{}, nil, RepoScanReport{}, err
	}
	spec, err := readRepoSpec(root)
	if err != nil {
		return Catalog{}, nil, RepoScanReport{}, err
	}
	scan, err := scanRepository(root, spec)
	if err != nil {
		return Catalog{}, nil, RepoScanReport{}, err
	}
	for _, name := range scan.Tracked {
		report(name, "queued", "waiting to verify artifact", false)
	}
	for _, name := range scan.Untracked {
		report(name, "untracked", "not selected by the repository", true)
	}
	for _, name := range scan.Missing {
		report(name, "missing", "referenced artifact is missing", true)
	}
	for _, name := range scan.Unsafe {
		report(name, "unsafe", "artifact is not a safe regular qcow2 file", true)
	}
	if len(scan.Missing) != 0 || len(scan.Unsafe) != 0 {
		return Catalog{}, nil, scan, fmt.Errorf("repository has %d missing and %d unsafe artifacts", len(scan.Missing), len(scan.Unsafe))
	}
	catalog := Catalog{Schema: ManifestSchema, Version: spec.Revision, Defaults: spec.Defaults, Images: make(map[string]CatalogImage, len(spec.Images))}
	manager := disk.Manager{QEMUImg: b.QEMUImg, Runner: b.Runner}
	for _, imageName := range sortedKeys(spec.Images) {
		sourceImage := spec.Images[imageName]
		imageRecord := CatalogImage{Aliases: append([]string(nil), sourceImage.Aliases...), Boot: sourceImage.Boot, Channels: make(map[string]string, len(sourceImage.Channels)), Versions: make(map[string]CatalogVersion, len(sourceImage.Versions))}
		for channel, version := range sourceImage.Channels {
			imageRecord.Channels[channel] = version
		}
		for _, versionName := range sortedKeys(sourceImage.Versions) {
			sourceVersion := sourceImage.Versions[versionName]
			version := CatalogVersion{Status: sourceVersion.Status, Provenance: sourceVersion.Provenance, Variants: make(map[string]Artifact, len(sourceVersion.Variants))}
			if version.Status == "" {
				version.Status = "unknown"
			}
			for _, arch := range sortedKeys(sourceVersion.Variants) {
				sourceVariant := sourceVersion.Variants[arch]
				filename, _ := repoVariantFilename(imageName, versionName, arch, sourceVariant)
				pathname := filepath.Join(root, RepoImagesDir, filename)
				active = filename
				if err := ctx.Err(); err != nil {
					return Catalog{}, nil, scan, err
				}
				report(filename, "hashing", "computing SHA-256", false)
				before, err := os.Lstat(pathname)
				if err != nil || !before.Mode().IsRegular() || before.Size() <= 0 || before.Size() > MaxArtifactSize {
					return Catalog{}, nil, scan, fmt.Errorf("unsafe repository artifact %s", pathname)
				}
				digest, size, err := digestFileWithProgress(pathname, b.Progress, activity.Event{Phase: "image-verify", Message: "computing SHA-256"})
				if err != nil {
					return Catalog{}, nil, scan, err
				}
				report(filename, "checking", "inspecting qcow2 metadata", false)
				info, err := manager.Inspect(ctx, pathname)
				if err != nil {
					return Catalog{}, nil, scan, fmt.Errorf("inspect repository artifact %s: %w", filename, err)
				}
				if err := disk.ValidateBase(info); err != nil {
					return Catalog{}, nil, scan, fmt.Errorf("validate repository artifact %s: %w", filename, err)
				}
				report(filename, "checking", "checking qcow2 integrity", false)
				if err := manager.CheckBase(ctx, pathname); err != nil {
					return Catalog{}, nil, scan, fmt.Errorf("check repository artifact %s: %w", filename, err)
				}
				after, err := os.Lstat(pathname)
				if err != nil || before.Size() != after.Size() || before.ModTime() != after.ModTime() || size != before.Size() {
					return Catalog{}, nil, scan, fmt.Errorf("repository artifact changed while scanning: %s", filename)
				}
				report(filename, "verified", fmt.Sprintf("SHA-256 and qcow2 verified, %d bytes", size), true)
				version.Variants[arch] = Artifact{
					File: "images/" + filename, Upstream: sourceVariant.Upstream,
					SHA256: digest, Format: "qcow2", ArtifactSize: size, VirtualSize: info.VirtualSize,
					SourceUser: sourceVariant.SourceUser, Boot: sourceVariant.Boot, Status: sourceVariant.Status, Provenance: sourceVariant.Provenance,
				}
			}
			imageRecord.Versions[versionName] = version
		}
		catalog.Images[imageName] = imageRecord
	}
	active = "catalog.json"
	report(active, "checking", "validating catalog metadata", false)
	// Compare at the published revision first so a no-change rebuild is byte-identical.
	var previous uint64
	if published != nil {
		current, err := strictCatalog(published)
		if err != nil {
			return Catalog{}, nil, scan, fmt.Errorf("existing catalog is invalid: %w", err)
		}
		previous = current.Version
	}
	if spec.Revision == 0 {
		catalog.Version = max(previous, 1)
	}
	if err := catalog.Validate(); err != nil {
		return Catalog{}, nil, scan, err
	}
	data, err := fsutil.MarshalJSONIndent(catalog)
	if err != nil {
		return Catalog{}, nil, scan, err
	}
	if spec.Revision == 0 && !bytes.Equal(published, data) {
		if previous == math.MaxUint64 {
			return Catalog{}, nil, scan, errors.New("repository revision exhausted")
		}
		catalog.Version = max(previous+1, uint64(time.Now().UnixMilli()))
		data, err = fsutil.MarshalJSONIndent(catalog)
	} else if catalog.Version < previous || catalog.Version == previous && !bytes.Equal(published, data) {
		return Catalog{}, nil, scan, fmt.Errorf("repo revision %d conflicts with existing revision %d; bump revision first", catalog.Version, previous)
	}
	return catalog, data, scan, err
}

// Resolve user-selected directory aliases once, before publishing catalog.json.
// The final output entry still goes through AtomicWrite's no-symlink check.
func resolveRepositoryRoot(root string) (string, error) {
	root, err := fsutil.UserPath(root, "")
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(root)
}

func (b RepoBuilder) Build(ctx context.Context, root string) (_ RepoBuildResult, returnErr error) {
	root, err := resolveRepositoryRoot(root)
	if err != nil {
		return RepoBuildResult{}, err
	}
	held, err := lock.AcquireDirectory(ctx, root)
	if err != nil {
		return RepoBuildResult{}, err
	}
	defer func() { returnErr = lock.JoinRelease(returnErr, held, "repository build") }()
	target := filepath.Join(root, CatalogFilename)
	existing, _, err := fsutil.ReadBoundedRegular(target, MaxManifestSize)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return RepoBuildResult{}, err
	}
	catalog, data, scan, err := b.materialize(ctx, root, existing)
	if err != nil {
		return RepoBuildResult{Scan: scan}, err
	}
	if err := fsutil.AtomicWrite(target, data, 0o644); err != nil {
		return RepoBuildResult{}, err
	}
	return RepoBuildResult{Catalog: catalog, Path: target, Bytes: len(data), Scan: scan}, nil
}

func (b RepoBuilder) Verify(ctx context.Context, root string) (RepoBuildResult, error) {
	root, err := resolveRepositoryRoot(root)
	if err != nil {
		return RepoBuildResult{}, err
	}
	target := filepath.Join(root, CatalogFilename)
	existing, _, err := fsutil.ReadBoundedRegular(target, MaxManifestSize)
	if err != nil {
		return RepoBuildResult{}, err
	}
	catalog, data, scan, err := b.materialize(ctx, root, existing)
	if err != nil {
		return RepoBuildResult{Scan: scan}, err
	}
	if !bytes.Equal(existing, data) {
		return RepoBuildResult{}, errors.New("catalog.json is stale or differs from repo.yaml and images")
	}
	return RepoBuildResult{Catalog: catalog, Path: target, Bytes: len(data), Scan: scan}, nil
}
