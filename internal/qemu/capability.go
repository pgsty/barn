package qemu

import (
	"errors"
	"fmt"
	"strings"
)

// QEMU prints one device per line, e.g. name "scsi-cd", bus SCSI, desc "...".
// Only the model and its aliases can be passed to -device. In particular,
// a transitional model or a mention in a description is not a match.
func deviceNames(help string) map[string]bool {
	names := make(map[string]bool)
	for line := range strings.Lines(help) {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, `name "`); ok {
			model, extra, ok := strings.Cut(rest, `"`)
			if ok {
				names[model] = true
				if _, alias, found := strings.Cut(extra, `, alias "`); found {
					if value, _, closed := strings.Cut(alias, `"`); closed {
						names[value] = true
					}
				}
			}
			continue
		}
		for model := range strings.FieldsSeq(line) {
			names[model] = true
		}
	}
	return names
}

// ValidateBootDeviceHelp checks the disk, management NIC and NoCloud drive
// models used by appendDiskDevices and the management network.
func ValidateBootDeviceHelp(output string) error {
	names := deviceNames(output)
	var missing []string
	for _, model := range []string{"virtio-blk-pci", "virtio-net-pci", "virtio-scsi-pci", "scsi-cd"} {
		if !names[model] {
			missing = append(missing, model)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("QEMU binary lacks required devices: %s", strings.Join(missing, ", "))
	}
	return nil
}

// ValidateShareDeviceHelp checks the optional 9p PCI transport. Distributors
// may compile VirtFS out.
func ValidateShareDeviceHelp(output string) error {
	if deviceNames(output)["virtio-9p-pci"] {
		return nil
	}
	return errors.New("QEMU binary lacks virtio-9p-pci (VirtFS may be disabled)")
}

// ValidateTimeDeviceHelp checks both devices used in new and upgraded
// invocations. A transitional-only controller cannot satisfy these argv.
func ValidateTimeDeviceHelp(output string) error {
	names := deviceNames(output)
	if !names["virtio-serial-pci"] {
		return errors.New("QEMU binary lacks virtio-serial-pci for the Barn time channel")
	}
	if !names["virtserialport"] {
		return errors.New("QEMU binary lacks virtserialport for the Barn time channel")
	}
	return nil
}
