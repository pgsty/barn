package spec

import "fmt"

const (
	MaxVirtualCPUs = 256
	MinMemory      = 512 << 20
)

// ValidateCompute checks effective resources after scaling. The same limits
// apply when validating an inventory, building QEMU argv and resizing a VM.
func ValidateCompute(cpus int, memory int64) error {
	if cpus < 1 || cpus > MaxVirtualCPUs {
		return fmt.Errorf("CPU count %d is outside 1..%d", cpus, MaxVirtualCPUs)
	}
	if memory < MinMemory || memory%(1<<20) != 0 {
		return fmt.Errorf("memory %d must be at least %d MiB and MiB-aligned", memory, MinMemory>>20)
	}
	return nil
}

// ValidateDiskSize rejects sizes that qemu-img would round or refuse.
func ValidateDiskSize(size int64) error {
	if size <= 0 || size%512 != 0 {
		return fmt.Errorf("disk size %d must be positive and align to 512 bytes", size)
	}
	return nil
}
