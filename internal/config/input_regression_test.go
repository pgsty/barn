package config

import (
	"fmt"
	"strings"
	"testing"
)

func TestInventoryRejectsLossyNumbers(t *testing.T) {
	for _, value := range []string{"vm_cpu: 1.9", "vm_mem: 1.5", "vm_disk: 17179869248", "vm_mem: 17592186048512", "vm_disks: [{size: 17179869248, path: /data}]"} {
		t.Run(value, func(t *testing.T) {
			data := fmt.Sprintf("all:\n  children:\n    meta:\n      hosts:\n        10.10.10.10: {%s}\n", value)
			if _, err := ParseInventory([]byte(data)); err == nil {
				t.Fatal("lossy numeric input accepted")
			} else if !strings.Contains(err.Error(), "integer") && !strings.Contains(err.Error(), "overflowing") {
				t.Fatalf("unexpected rejection: %v", err)
			}
		})
	}
}

func TestInventoryRejectsTrailingDocuments(t *testing.T) {
	data := "all:\n  hosts:\n    10.10.10.10: {}\n---\nall:\n  hosts:\n    10.10.10.11: {}\n"
	if _, err := ParseInventory([]byte(data)); err == nil || !strings.Contains(err.Error(), "one YAML document") {
		t.Fatalf("parse: %v", err)
	}
	if _, err := DetectFormat([]byte(data)); err == nil {
		t.Fatal("format detection ignored trailing document")
	}
}

func TestInventoryDiskSizeStringRequiresUnit(t *testing.T) {
	unitless := "all:\n  hosts:\n    10.10.10.10: { nodename: meta, vm_disks: [{ path: /data, size: \"64\" }] }\n"
	if _, err := ParseInventory([]byte(unitless)); err == nil {
		t.Fatal("unitless vm_disks[].size string \"64\" was accepted")
	}
	for _, valid := range []string{
		"all:\n  hosts:\n    10.10.10.10: { nodename: meta, vm_disks: [{ path: /data, size: 64 }] }\n",
		"all:\n  hosts:\n    10.10.10.10: { nodename: meta, vm_disks: [{ path: /data, size: \"64GiB\" }] }\n",
	} {
		parsed, err := ParseInventory([]byte(valid))
		if err != nil || len(parsed.Nodes) != 1 || len(parsed.Nodes[0].Disks) != 1 || parsed.Nodes[0].Disks[0].Size != 64<<30 {
			t.Fatalf("valid disk size failed: %+v, %v", parsed, err)
		}
	}
}

func TestInventoryValidatesEffectiveResourcesAndMounts(t *testing.T) {
	for _, tc := range []struct{ fragment, want string }{
		{"vm_mem: 4GB", "MiB-aligned"},
		{"vm_disk: 65001MB", "512 bytes"},
		{"vm_disks: [{path: /data, size: 65001MB}]", "512 bytes"},
		{"vm_disks: [{path: /home, size: 1}]", "SSH directory"},
		{"vm_disks: [{path: /home/dba/.ssh, size: 1}]", "SSH directory"},
		{"vm_disks: [{path: /data, size: 1}, {path: /data/pg, size: 2}]", "overlap"},
		{"vm_disks: [{path: /data/pg, size: 1}, {path: /data, size: 2}]", "overlap"},
		{"vm_mem: 4GiB, vm_disk: 64GB, vm_disks: [{path: /data, size: 1}, {path: /data2, size: 2}]", ""},
	} {
		t.Run(tc.fragment, func(t *testing.T) {
			data := "all:\n  hosts:\n    10.10.10.10: {nodename: meta, " + tc.fragment + "}\n"
			_, err := ParseInventory([]byte(data))
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("parse = %v, want %q", err, tc.want)
			}
		})
	}
}
