package setup

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pgsty/barn/internal/config"
	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/spec"
	"github.com/pgsty/barn/internal/state"
)

// Selection captures the resolved inventory and publication plan for `barn setup`.
type Selection struct {
	Profile         string
	Image           string
	Arch            string
	TemplateOptions config.TemplateOptions
	Resolved        spec.Resolved
	File            config.File
	ConfigData      []byte
	OriginalConfig  []byte
	ConfigPath      string
	Generated       bool
	Publish         bool
	ExplicitNetwork bool
}

// DiscoverConfig returns the first existing discovery-name path in cwd.
func DiscoverConfig(cwd string) (string, error) {
	for _, name := range config.DiscoveryNames {
		candidate := filepath.Join(cwd, name)
		info, err := os.Stat(candidate)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("configuration is not a regular file: %s", candidate)
		}
		return candidate, nil
	}
	return "", nil
}

// LoadFile expands a user inventory path, parses it, and resolves it.
func LoadFile(path string, options ...config.InventoryOptions) (config.File, spec.Resolved, error) {
	absolute, err := fsutil.UserPath(path, "")
	if err != nil {
		return config.File{}, spec.Resolved{}, err
	}
	file, err := config.LoadPath(absolute, options...)
	if err != nil {
		return config.File{}, spec.Resolved{}, err
	}
	resolved, err := file.Resolve()
	return file, resolved, err
}

func generateProfile(name, cidr, target string, options config.TemplateOptions) (Selection, error) {
	data, err := config.TemplateWithOptions(name, cidr, options)
	if err != nil {
		return Selection{}, err
	}
	file, err := config.ParseInventory(data, config.InventoryOptions{DefaultImage: options.DefaultImage})
	if err != nil {
		return Selection{}, err
	}
	resolved, err := file.Resolve()
	if err != nil {
		return Selection{}, err
	}
	return Selection{
		Profile:         name,
		Image:           file.Nodes[0].Image,
		Arch:            file.Arch,
		TemplateOptions: options,
		Resolved:        resolved,
		File:            file,
		ConfigData:      data,
		ConfigPath:      target,
		Generated:       true,
		Publish:         true,
		ExplicitNetwork: cidr != "",
	}, nil
}

func sameResourceBases(left, right []config.ResourceResolution) bool {
	if len(left) != len(right) {
		return false
	}
	byName := make(map[string]config.ResourceResolution, len(left))
	for _, value := range left {
		byName[value.Node] = value
	}
	for _, value := range right {
		other, ok := byName[value.Node]
		if !ok || other.CPU != value.CPU || other.Memory != value.Memory || other.Scale != value.Scale || other.Disk != value.Disk {
			return false
		}
	}
	return true
}

func templateResourceOverrides(resources []config.ResourceResolution) config.ResourceOverrides {
	if len(resources) == 0 {
		return config.ResourceOverrides{}
	}
	first := resources[0]
	return config.ResourceOverrides{CPU: &first.CPU, Memory: &first.Memory, Scale: &first.Scale, Disk: &first.Disk}
}

func reconcileGeneratedTarget(selection Selection) (Selection, error) {
	info, err := os.Stat(selection.ConfigPath)
	if errors.Is(err, os.ErrNotExist) {
		return selection, nil
	}
	if err != nil {
		return selection, err
	}
	if !info.Mode().IsRegular() {
		return selection, fmt.Errorf("%s is not a regular file; setup will not write through it", selection.ConfigPath)
	}
	existingFile, existingResolved, err := LoadFile(selection.ConfigPath, config.InventoryOptions{DefaultImage: selection.TemplateOptions.DefaultImage})
	if err != nil {
		return selection, fmt.Errorf("existing configuration is invalid and was preserved: %w", err)
	}
	wantedHash, err := spec.Hash(selection.Resolved)
	if err != nil {
		return selection, err
	}
	existingHash, err := spec.Hash(existingResolved)
	if err != nil {
		return selection, err
	}
	if wantedHash != existingHash || !sameResourceBases(existingFile.Resources, selection.File.Resources) {
		return selection, failure.New(failure.Conflict, fmt.Errorf("existing %s differs from the %s template and was kept", selection.ConfigPath, selection.Profile)).Then(fmt.Sprintf("barn setup -f %s, or run setup in another directory", fsutil.ShellQuote(selection.ConfigPath)))
	}
	selection.File = existingFile
	selection.Resolved = existingResolved
	selection.Publish = false
	// Once the file exists it is user-owned input. Setup may reuse it but must
	// never auto-rebase it while solving a host-network conflict.
	selection.Generated = false
	return selection, nil
}

// ResolveSelection chooses the inventory for `barn setup` from an explicit file,
// a discovered working-directory inventory, or a generated built-in template.
func ResolveSelection(profileName, filePath, cidr string, options config.TemplateOptions, hasOverrides bool, cwd string) (Selection, error) {
	target := filepath.Join(cwd, "barn.yml")
	if filePath != "" && profileName != "" {
		return Selection{}, failure.New(failure.Usage, errors.New("setup accepts either a lab template or -f, not both"))
	}
	if filePath != "" && hasOverrides {
		return Selection{}, failure.New(failure.Usage, errors.New("--image/--arch and resource flags apply only to a generated lab template; edit the existing inventory instead"))
	}
	if filePath != "" && cidr != "" {
		return Selection{}, failure.New(failure.Usage, errors.New("--cidr cannot change the network of an existing inventory; edit its addresses instead"))
	}
	if filePath != "" {
		absolute, err := fsutil.UserPath(filePath, "")
		if err != nil {
			return Selection{}, err
		}
		file, resolved, err := LoadFile(absolute, config.InventoryOptions{DefaultImage: options.DefaultImage})
		if err != nil {
			return Selection{}, err
		}
		return Selection{Resolved: resolved, File: file, ConfigPath: absolute}, nil
	}
	discovered, err := DiscoverConfig(cwd)
	if err != nil {
		return Selection{}, err
	}
	if discovered != "" && profileName == "" {
		if hasOverrides {
			return Selection{}, failure.New(failure.Usage, errors.New("--image/--arch and resource flags apply only to a generated lab template; pass a template name or edit the discovered inventory"))
		}
		if cidr != "" {
			return Selection{}, failure.New(failure.Usage, errors.New("--cidr cannot silently rebase the discovered configuration; edit the file as one coordinated change"))
		}
		file, resolved, err := LoadFile(discovered, config.InventoryOptions{DefaultImage: options.DefaultImage})
		if err != nil {
			return Selection{}, err
		}
		selection := Selection{Resolved: resolved, File: file, ConfigPath: discovered}
		return RecognizeDefaultTemplate(selection), nil
	}
	if profileName == "" {
		profileName = "meta"
	}
	if !config.ValidTemplate(profileName) {
		return Selection{}, failure.New(failure.Usage, fmt.Errorf("unknown lab template %q; available: %s", profileName, strings.Join(config.TemplateNames(), ", ")))
	}
	if discovered != "" {
		// Repeating `barn setup <template>` over the file it generated is
		// idempotent; a different existing configuration is preserved.
		target = discovered
	}
	selection, err := generateProfile(profileName, cidr, target, options)
	if err != nil {
		return Selection{}, err
	}
	return reconcileGeneratedTarget(selection)
}

// Rebase regenerates a fresh built-in template on another private /24 subnet.
func (selection *Selection) Rebase(cidr string) error {
	if !selection.Generated || selection.ExplicitNetwork {
		return errors.New("setup selection cannot be automatically rebased")
	}
	rebased, err := generateProfile(selection.Profile, cidr, selection.ConfigPath, selection.TemplateOptions)
	if err != nil {
		return err
	}
	rebased.ExplicitNetwork = false
	if len(selection.OriginalConfig) > 0 {
		rebased.OriginalConfig = selection.OriginalConfig
		*selection = rebased
		return nil
	}
	resolved, err := reconcileGeneratedTarget(rebased)
	if err != nil {
		return err
	}
	*selection = resolved
	return nil
}

// RecognizeDefaultTemplate marks an untouched built-in template in a fresh
// deployment as eligible for automatic subnet rebase. An explicit -f, custom
// inventory, symlink, or any existing node keeps its chosen network.
func RecognizeDefaultTemplate(selection Selection) Selection {
	// A linked inventory is user-managed input, even when its bytes match a
	// built-in template. Reuse it without rebasing its target automatically.
	if info, err := os.Lstat(selection.ConfigPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return selection
	}
	root, err := state.ResolveDataRoot()
	if err != nil {
		return selection
	}
	store := state.Store{Root: root}
	if _, err := store.ReadDeployment(); !errors.Is(err, os.ErrNotExist) {
		return selection
	}
	if nodes, err := store.ListNodes(); err != nil || len(nodes) != 0 {
		return selection
	}
	data, err := os.ReadFile(selection.ConfigPath)
	if err != nil {
		return selection
	}
	if len(selection.File.Nodes) == 0 {
		file, resolved, loadErr := LoadFile(selection.ConfigPath)
		if loadErr != nil {
			return selection
		}
		selection.File, selection.Resolved = file, resolved
	}
	// Recognize only byte-for-byte generated templates, preserving both explicit
	// choices if network setup needs to move a fresh lab to another subnet.
	images := []string{""}
	if len(selection.File.Nodes) != 0 {
		selectedImage := selection.File.Nodes[0].Image
		allSame := true
		for _, node := range selection.File.Nodes[1:] {
			if node.Image != selectedImage {
				allSame = false
				break
			}
		}
		if allSame && selectedImage != "" {
			images = append(images, selectedImage)
		}
	}
	for _, profile := range config.TemplateNames() {
		for _, selectedImage := range images {
			for _, selectedArch := range []string{"", selection.File.Arch} {
				overrides := templateResourceOverrides(selection.File.Resources)
				template, err := config.TemplateWithOptions(profile, "", config.TemplateOptions{Image: selectedImage, Arch: selectedArch, Resources: overrides})
				if err == nil && bytes.Equal(template, data) {
					selection.Profile, selection.Generated = profile, true
					selection.Image, selection.Arch = selection.File.Nodes[0].Image, selection.File.Arch
					selection.TemplateOptions = config.TemplateOptions{Image: selectedImage, Arch: selectedArch, Resources: overrides}
					selection.OriginalConfig = data
					return selection
				}
			}
		}
	}
	return selection
}

// PublishConfig atomically creates a generated inventory or safely updates an
// untouched built-in template after backing up the original bytes.
func PublishConfig(selection Selection) error {
	target, err := fsutil.ResolveParent(selection.ConfigPath)
	if err != nil {
		return err
	}
	selection.ConfigPath = target
	if len(selection.OriginalConfig) == 0 {
		return fsutil.AtomicCreate(selection.ConfigPath, selection.ConfigData, 0o600)
	}
	info, err := os.Lstat(selection.ConfigPath)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("generated inventory is no longer a regular file")
	}
	current, err := os.ReadFile(selection.ConfigPath)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, selection.OriginalConfig) {
		return fmt.Errorf("%s changed during setup; its content was preserved", selection.ConfigPath)
	}
	backup := selection.ConfigPath + ".before-network-change"
	// An earlier rebase of this same default template already kept it; any
	// other existing backup is never overwritten.
	if !sameRegularFile(backup, current) {
		if err := fsutil.AtomicCreate(backup, current, info.Mode().Perm()); err != nil {
			return fmt.Errorf("preserve original inventory at %s: %w", backup, err)
		}
	}
	current, err = os.ReadFile(selection.ConfigPath)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, selection.OriginalConfig) {
		return fmt.Errorf("%s changed during setup; its content was preserved", selection.ConfigPath)
	}
	return fsutil.AtomicWrite(selection.ConfigPath, selection.ConfigData, info.Mode().Perm())
}

// sameRegularFile reports whether path is a regular file holding exactly data.
func sameRegularFile(path string, data []byte) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(data)) {
		return false
	}
	current, err := os.ReadFile(path)
	return err == nil && bytes.Equal(current, data)
}
