package qemu

import (
	"strings"
	"testing"
)

func TestValidateShareDeviceHelp(t *testing.T) {
	t.Parallel()
	if err := ValidateShareDeviceHelp(`name "virtio-9p-pci", bus PCI, desc "Virtio 9p Transport"`); err != nil {
		t.Fatal(err)
	}
	for _, output := range []string{
		`name "virtio-net-pci", bus PCI`,
		`name "virtio-9p-pci-transitional", bus PCI`,
		`name "prefix-virtio-9p-pci", bus PCI`,
	} {
		if err := ValidateShareDeviceHelp(output); err == nil {
			t.Fatalf("QEMU help without the exact VirtFS device was accepted: %q", output)
		}
	}
}

func TestValidateTimeDeviceHelp(t *testing.T) {
	if err := ValidateTimeDeviceHelp(`name "virtio-serial-pci", bus PCI
name "virtserialport", bus virtio-serial-bus`); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"virtio-serial-pci", "virtserialport", "virtio-serial-pci-non-transitional virtserialport", "virtio-serial-pci other-virtserialport"} {
		if err := ValidateTimeDeviceHelp(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestValidateBootDeviceHelpChecksExactModelsAndAliases(t *testing.T) {
	const help = `Storage devices:
name "virtio-blk-pci", bus PCI, alias "virtio-blk"
name "virtio-scsi-pci", bus PCI
name "scsi-cd", bus SCSI
name "virtio-net-pci", bus PCI`
	if err := ValidateBootDeviceHelp(help); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"virtio-blk-pci", "virtio-scsi-pci", "scsi-cd", "virtio-net-pci"} {
		wrong := strings.Replace(help, name, name+"-transitional", 1)
		if err := ValidateBootDeviceHelp(wrong + "\n" + `name "other", desc "` + name + `"`); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("expected missing %s, got %v", name, err)
		}
		if err := ValidateBootDeviceHelp(wrong + "\n" + `name "other", bus PCI, alias "` + name + `"`); err != nil {
			t.Fatal(err)
		}
	}
}
