package qemu

import (
	"errors"
	"regexp"
)

var shareDevicePattern = regexp.MustCompile(`(^|[^A-Za-z0-9_.-])virtio-9p-pci([^A-Za-z0-9_.-]|$)`)

// ValidateShareDeviceHelp proves that the exact QEMU binary exposes the 9p
// PCI transport. Version numbers alone are insufficient because distributors
// may compile VirtFS out.
func ValidateShareDeviceHelp(output string) error {
	if shareDevicePattern.MatchString(output) {
		return nil
	}
	return errors.New("QEMU binary lacks virtio-9p-pci (VirtFS may be disabled)")
}

var serialControllerPattern = regexp.MustCompile(`(^|[^A-Za-z0-9_.-])virtio-serial-pci([^A-Za-z0-9_.-]|$)`)
var serialPortPattern = regexp.MustCompile(`(^|[^A-Za-z0-9_.-])virtserialport([^A-Za-z0-9_.-]|$)`)

// ValidateTimeDeviceHelp checks both devices used in new and upgraded
// invocations. A transitional-only controller cannot satisfy these argv.
func ValidateTimeDeviceHelp(output string) error {
	if !serialControllerPattern.MatchString(output) {
		return errors.New("QEMU binary lacks virtio-serial-pci for the Barn time channel")
	}
	if !serialPortPattern.MatchString(output) {
		return errors.New("QEMU binary lacks virtserialport for the Barn time channel")
	}
	return nil
}
