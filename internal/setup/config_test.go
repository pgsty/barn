package setup

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pgsty/barn/internal/config"
	"github.com/pgsty/barn/internal/failure"
)

func TestSetupReportsDanglingInventoryBeforeFallback(t *testing.T) {
	cwd := t.TempDir()
	path := filepath.Join(cwd, "barn.yml")
	if err := os.Symlink("missing.yml", path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "pigsty.yml"), []byte("unused"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"", "meta"} {
		_, err := ResolveSelection(profile, "", "", config.TemplateOptions{}, false, cwd)
		if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "does not exist") {
			t.Fatalf("setup %q ignored the selected inventory: %v", profile, err)
		}
	}
}

func TestFreshUntouchedInitCanUseAnAvailableNetwork(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("BARN_HOME", t.TempDir())
	path := filepath.Join(cwd, "barn.yml")
	original, err := config.TemplateWithOptions("dual", "", config.TemplateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	selection, err := ResolveSelection("", "", "", config.TemplateOptions{}, false, cwd)
	if err != nil || !selection.Generated || selection.Publish {
		t.Fatalf("selection=%+v err=%v", selection, err)
	}
	if err := selection.Rebase("172.31.251.0/24"); err != nil {
		t.Fatal(err)
	}
	if err := PublishConfig(selection); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "172.31.251.10") {
		t.Fatalf("rebased inventory=%s %v", data, err)
	}
	backup, err := os.ReadFile(path + ".before-network-change")
	if err != nil || !bytes.Equal(backup, original) {
		t.Fatalf("original not preserved: %s %v", backup, err)
	}
	// Restoring the untouched default and rebasing again reuses the identical
	// backup instead of failing; a different backup is still never replaced.
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PublishConfig(selection); err != nil {
		t.Fatalf("repeated rebase: %v", err)
	}
	if err := os.WriteFile(path+".before-network-change", []byte("user notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PublishConfig(selection); err == nil {
		t.Fatal("a different existing backup was overwritten")
	}
}

func TestFreshGeneratedImageTemplateCanRebaseWithoutDroppingImage(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("BARN_HOME", t.TempDir())
	path := filepath.Join(cwd, "barn.yml")
	original, err := config.TemplateWithOptions("dual", "", config.TemplateOptions{Image: "el9"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	selection, err := ResolveSelection("", "", "", config.TemplateOptions{}, false, cwd)
	if err != nil || !selection.Generated || selection.Image != "el9" {
		t.Fatalf("image template should be recognized: %+v, %v", selection, err)
	}
	if err := selection.Rebase("172.31.251.0/24"); err != nil {
		t.Fatal(err)
	}
	if err := PublishConfig(selection); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(data, []byte("vm_image: el9\n")) || !bytes.Contains(data, []byte("172.31.251.10")) {
		t.Fatalf("rebased image inventory=%s %v", data, err)
	}
}

func TestGeneratedArchitectureSurvivesDiscoveryAndNetworkRebase(t *testing.T) {
	for _, guest := range []string{"native", "amd64", "arm64"} {
		for _, selectedImage := range []string{"", "el9"} {
			t.Run(guest+"/"+selectedImage, func(t *testing.T) {
				cwd := t.TempDir()
				t.Setenv("BARN_HOME", t.TempDir())
				selection, err := ResolveSelection("dual", "", "", config.TemplateOptions{Image: selectedImage, Arch: guest}, true, cwd)
				if err != nil {
					t.Fatal(err)
				}
				if err := PublishConfig(selection); err != nil {
					t.Fatal(err)
				}
				selection, err = ResolveSelection("", "", "", config.TemplateOptions{}, false, cwd)
				wantImage := selectedImage
				if wantImage == "" {
					wantImage = "d13"
				}
				if err != nil || !selection.Generated || selection.Arch != guest || selection.Image != wantImage {
					t.Fatalf("generated architecture not recognized: %+v %v", selection, err)
				}
				if err := selection.Rebase("172.31.251.0/24"); err != nil {
					t.Fatal(err)
				}
				if err := PublishConfig(selection); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(selection.ConfigPath)
				if err != nil || !strings.Contains(string(data), "vm_arch: "+guest) || !strings.Contains(string(data), "172.31.251.10") {
					t.Fatalf("rebase lost guest choice: %s %v", data, err)
				}
				if selectedImage != "" && !strings.Contains(string(data), "vm_image: "+selectedImage) {
					t.Fatalf("rebase lost image: %s", data)
				}
				for _, filePath := range []string{"", selection.ConfigPath} {
					if _, err := ResolveSelection("", filePath, "", config.TemplateOptions{Arch: "amd64"}, true, cwd); err == nil {
						t.Fatal("setup accepted a template override on an existing inventory")
					}
				}
			})
		}
	}
}

func TestSetupPublishesThroughDirectoryAliasAndReusesLinkedInventory(t *testing.T) {
	root := t.TempDir()
	t.Setenv("BARN_HOME", t.TempDir())
	directory := filepath.Join(root, "real")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "linked")
	if err := os.Symlink(directory, link); err != nil {
		t.Fatal(err)
	}
	selection, err := ResolveSelection("meta", "", "", config.TemplateOptions{}, false, link)
	if err != nil {
		t.Fatal(err)
	}
	if err := PublishConfig(selection); err != nil {
		t.Fatalf("publish in linked directory: %v", err)
	}
	linkedInventory := filepath.Join(root, "barn.yml")
	if err := os.Symlink(filepath.Join(directory, "barn.yml"), linkedInventory); err != nil {
		t.Fatal(err)
	}
	selection, err = ResolveSelection("", "", "", config.TemplateOptions{}, false, root)
	if err != nil || selection.Generated || selection.Publish || selection.ConfigPath != linkedInventory {
		t.Fatalf("linked inventory should be reused: %+v, %v", selection, err)
	}
}

func TestSetupPreservesExplicitCustomAndConcurrentlyEditedInventory(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("BARN_HOME", t.TempDir())
	path := filepath.Join(cwd, "barn.yml")
	original, err := config.TemplateWithOptions("meta", "", config.TemplateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	explicit, err := ResolveSelection("", path, "", config.TemplateOptions{}, false, cwd)
	if err != nil || explicit.Generated {
		t.Fatalf("explicit file changed: %+v %v", explicit, err)
	}
	selection, err := ResolveSelection("", "", "", config.TemplateOptions{}, false, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if err := selection.Rebase("172.31.251.0/24"); err != nil {
		t.Fatal(err)
	}
	edited := append(original, []byte("# user edits\n")...)
	if err := os.WriteFile(path, edited, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PublishConfig(selection); err == nil {
		t.Fatal("concurrent edit overwritten")
	}
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, edited) {
		t.Fatalf("concurrent data lost: %s %v", data, err)
	}
	custom, err := ResolveSelection("", "", "", config.TemplateOptions{}, false, cwd)
	if err != nil || custom.Generated {
		t.Fatalf("custom file eligible for rebase: %+v %v", custom, err)
	}
}

func TestDiscoveredConfigRejectsCIDRAsUsageError(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("BARN_HOME", t.TempDir())
	original, err := config.TemplateWithOptions("meta", "", config.TemplateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "barn.yml"), original, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = ResolveSelection("", "", "172.31.251.0/24", config.TemplateOptions{}, false, cwd)
	if err == nil {
		t.Fatal("discovered config accepted --cidr")
	}
	if class, _, _ := failure.Classify(err); class != failure.Usage {
		t.Fatalf("class=%q err=%v, want usage", class, err)
	}
}

func TestConfigSizeErrorShowsFileLineValueAndExample(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.yml")
	data := []byte("all:\n  hosts:\n    10.10.10.10: { nodename: meta, vm_mem: 4GBB }\n")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := config.LoadPath(path)
	if err == nil {
		t.Fatal("invalid memory accepted")
	}
	for _, want := range []string{path, "line 3", "vm_mem", "4GBB", "4GiB"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("missing %q: %v", want, err)
		}
	}
}

func TestLoadFileExpandsHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, "lab.yml")
	data, err := config.TemplateWithOptions("meta", "", config.TemplateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadFile("~/lab.yml"); err != nil {
		t.Fatalf("LoadFile did not expand home: %v", err)
	}
}
