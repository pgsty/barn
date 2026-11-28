package naming

import (
	"strings"
	"testing"
)

func TestValidNodeNameContract(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"a", "meta", "node-1", strings.Repeat("a", 63)} {
		if !ValidNodeName(name) {
			t.Errorf("valid node name %q was rejected", name)
		}
	}
	for _, name := range []string{"", "Meta", "node_1", "-node", "node-", "node.example", "../node", strings.Repeat("a", 64)} {
		if ValidNodeName(name) {
			t.Errorf("invalid node name %q was accepted", name)
		}
	}
}

func TestClosestSuggestsWithinTwoEdits(t *testing.T) {
	t.Parallel()
	candidates := []string{"vm_cpu", "vm_mem", "vm_disk", "vm_disks"}
	for name, want := range map[string]string{"vm_cpus": "vm_cpu", "vm_dsk": "vm_disk", "vm_cpu": "", "vm_network": ""} {
		if got := Closest(name, candidates); got != want {
			t.Errorf("Closest(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestClosestSuggestsOnlyNearNodeNames(t *testing.T) {
	t.Parallel()
	nodes := []string{"pg-meta-1", "pg-test-1", "pg-test-2"}
	for name, want := range map[string]string{"pg-mta-1": "pg-meta-1", "hostname": "", "pg-meta-1": ""} {
		if got := Closest(name, nodes); got != want {
			t.Errorf("Closest(%q) = %q, want %q", name, got, want)
		}
	}
	// Two edits reach almost any short word: db and web must not claim these.
	for _, command := range []string{"ls", "ps", "id", "wc"} {
		if got := Closest(command, []string{"db", "web"}); got != "" {
			t.Errorf("Closest(%q) = %q, want none", command, got)
		}
	}
}

func TestValidUsernameDNSAndDiskNameContracts(t *testing.T) {
	t.Parallel()
	for _, user := range []string{"dba", "_dba", "op_1-a", strings.Repeat("u", 32)} {
		if !ValidUsername(user) {
			t.Errorf("valid username %q was rejected", user)
		}
	}
	for _, user := range []string{"", "Root", "1user", "-user", "user.name", strings.Repeat("u", 33)} {
		if ValidUsername(user) {
			t.Errorf("invalid username %q was accepted", user)
		}
	}
	for _, host := range []string{"meta", "db-1.internal", "10.10.10.10"} {
		if !ValidDNSName(host) {
			t.Errorf("valid DNS name %q was rejected", host)
		}
	}
	for _, host := range []string{"", "bad..name", ".leading", "trailing.", "Upper.Case"} {
		if ValidDNSName(host) {
			t.Errorf("invalid DNS name %q was accepted", host)
		}
	}
	for _, disk := range []string{"data", "pg-wal-1", "a"} {
		if !ValidDiskName(disk) {
			t.Errorf("valid disk name %q was rejected", disk)
		}
	}
	for _, disk := range []string{"", "1data", "data_1", "Data", strings.Repeat("d", 33)} {
		if ValidDiskName(disk) {
			t.Errorf("invalid disk name %q was accepted", disk)
		}
	}
}
