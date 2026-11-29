package preflight

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pgsty/barn/internal/execx"
	"github.com/pgsty/barn/internal/fsutil"
	darwinnet "github.com/pgsty/barn/internal/network/darwin"
	linuxnet "github.com/pgsty/barn/internal/network/linux"
	"github.com/pgsty/barn/internal/network/subnet"
)

type sharingRunner struct{}

func (sharingRunner) Run(_ context.Context, binary string, args ...string) (execx.Result, error) {
	command := binary + " " + strings.Join(args, " ")
	switch {
	case strings.HasPrefix(command, "/usr/bin/tail "):
		return execx.Result{}, errors.New("no Barn log")
	case command == "/bin/launchctl print system/com.apple.NetworkSharing":
		return execx.Result{Stdout: []byte("active count = 2\n")}, nil
	case strings.Contains(command, "-extract Host_Net_Address"):
		return execx.Result{Stdout: []byte("10.10.10.1\n")}, nil
	case strings.Contains(command, "-extract Host_Net_Mask"):
		return execx.Result{Stdout: []byte("255.255.255.0\n")}, nil
	default:
		return execx.Result{}, errors.New("unexpected command: " + command)
	}
}

type unreadableSharingRunner struct{}

func (unreadableSharingRunner) Run(ctx context.Context, binary string, args ...string) (execx.Result, error) {
	if strings.Contains(strings.Join(args, " "), "Host_Net_Address") {
		return execx.Result{}, errors.New("permission denied")
	}
	return (sharingRunner{}).Run(ctx, binary, args...)
}

func TestParseDarwinInterfacesAndRoutes(t *testing.T) {
	interfaces := parseDarwinInterfaces("en0: flags=1\n\tinet 192.168.0.11 netmask 0xffffff00 broadcast 192.168.0.255\nbridge100: flags=1\n\tinet 10.10.10.1 netmask 0xffffff00 broadcast 10.10.10.255\n")
	if len(interfaces) != 2 || interfaces[1].Interface != "bridge100" || interfaces[1].Prefix.Bits() != 24 {
		t.Fatalf("interfaces=%#v", interfaces)
	}
	routes := parseDarwinRoutes("Routing tables\n\nInternet:\nDestination Gateway Flags Netif Expire\ndefault 192.168.0.1 UGScg en0\n10 192.168.0.1 UGSc en7\n10.10.10/24 link#24 UCS bridge100 !\n10.10.10.128/25 10.0.0.1 UGSc utun9\n10.10.10.10 aa:bb:cc:dd:ee:ff UHLWI bridge100 100\n")
	if len(routes) != 3 || routes[0].Prefix.String() != "10.0.0.0/8" || routes[0].Interface != "en7" || routes[1].Prefix.String() != "10.10.10.0/24" || routes[1].Interface != "bridge100" || routes[2].Prefix.String() != "10.10.10.128/25" || routes[2].Interface != "utun9" {
		t.Fatalf("Darwin full routes=%#v", routes)
	}
}

func TestDarwinInterfaceOwnershipNeverAdoptsForeignExactAddress(t *testing.T) {
	layout := subnet.Default()
	marker := darwinnet.InterfaceMarker{Schema: 1, InterfaceID: "018f4b8e-1234-7abc-9def-0123456789ab", CIDR: layout.CIDR(), HostAddress: layout.HostAddress(), BSDName: "bridge100"}
	foreign := []InterfaceAddress{{Address: netip.MustParseAddr(layout.HostAddress()), Prefix: layout.Prefix(), Interface: "vboxnet0", Evidence: "foreign VirtualBox host-only interface"}}
	if darwinInterfaceObserved(foreign, layout, marker) {
		t.Fatal("foreign vboxnet0 exact .1/24 was adopted as the Barn interface")
	}
	owned := append(foreign, InterfaceAddress{Address: netip.MustParseAddr(layout.HostAddress()), Prefix: layout.Prefix(), Interface: "bridge100", Evidence: "marker-bound interface"})
	if !darwinInterfaceObserved(owned, layout, marker) {
		t.Fatal("marker-bound exact interface was not observed")
	}
	report := Evaluate(Request{OS: "darwin", Arch: "arm64", Purpose: Use, Layout: layout}, Snapshot{
		Installation: Installation{Status: "protected", CIDR: layout.CIDR(), HostAddress: layout.HostAddress(), Interface: marker.BSDName, Healthy: true},
		Routes:       []Route{{Prefix: layout.Prefix(), Interface: marker.BSDName, Evidence: "owned route"}},
		Interfaces:   owned,
	})
	if report.Ready || report.ExitCode != 6 {
		t.Fatalf("foreign exact interface did not remain a resource conflict: %#v", report)
	}
}

func TestParseLinuxInterfacesAndRoutes(t *testing.T) {
	interfaces := parseLinuxInterfaces("2: eth0    inet 192.168.0.10/24 brd 192.168.0.255 scope global eth0\n3: barn0    inet 172.31.251.1/24 scope global barn0\n")
	if len(interfaces) != 2 || interfaces[1].Interface != "barn0" || interfaces[1].Address.String() != "172.31.251.1" {
		t.Fatalf("interfaces=%#v", interfaces)
	}
	routes := parseLinuxRoutes("default via 192.168.0.1 dev eth0\n172.31.251.0/24 dev barn0 proto kernel scope link src 172.31.251.1\nlocal 172.31.251.1 dev barn0 table local proto kernel scope host\nblackhole 172.31.251.128/25 metric 10\nunreachable 172.31.251.64/26 metric 20\nbroadcast 172.31.251.255 dev barn0 table local\n")
	if len(routes) != 4 || routes[0].Prefix.String() != "172.31.251.0/24" || routes[1].Prefix.String() != "172.31.251.1/32" || routes[1].Kind != "local" || routes[2].Kind != "blackhole" || routes[2].Prefix.String() != "172.31.251.128/25" || routes[3].Kind != "unreachable" {
		t.Fatalf("routes=%#v", routes)
	}
}

func TestPlistArgumentsAndLinuxUnit(t *testing.T) {
	data := []byte(`["/opt/barn/libexec/socket_vmnet","--vmnet-mode=shared","--vmnet-gateway=172.31.251.1","--vmnet-dhcp-end=172.31.251.8","--vmnet-interface-id=018f4b8e-1234-7abc-9def-0123456789ab"]`)
	mode, _, gateway, dhcp, err := plistArguments(data)
	if err != nil || mode != "shared" || gateway != "172.31.251.1" || dhcp != "172.31.251.8" {
		t.Fatalf("mode=%q gateway=%q dhcp=%q err=%v", mode, gateway, dhcp, err)
	}
	layout, err := linuxNetworkLayout([]byte("[Network]\nAddress=172.31.251.1/24\n"))
	if err != nil || layout.CIDR() != "172.31.251.0/24" {
		t.Fatalf("layout=%#v err=%v", layout, err)
	}
}

func TestActiveNetworkSharingAndLinuxFamily(t *testing.T) {
	for input, want := range map[string]string{
		"ID=ubuntu\nID_LIKE=debian\n":                "debian",
		"ID=rocky\nID_LIKE=\"rhel centos fedora\"\n": "rpm",
	} {
		family, err := linuxnet.ParseFamily([]byte(input))
		if err != nil || string(family) != want {
			t.Fatalf("family(%q)=%q, %v", input, family, err)
		}
	}
	conflict, problem := (Probe{Runner: sharingRunner{}}).darwinSharingConflict(context.Background(), Request{OS: "darwin", Arch: "arm64", Purpose: Install, Layout: subnet.Default()}, Installation{Status: "absent"})
	if !strings.Contains(conflict, "Internet Sharing") || !strings.Contains(conflict, "10.10.10.0/24") {
		t.Fatalf("sharing conflict=%q", conflict)
	}
	if problem != nil {
		t.Fatalf("sharing problem=%q", problem)
	}
	if conflict, problem := (Probe{Runner: sharingRunner{}}).darwinSharingConflict(context.Background(), Request{OS: "darwin", Arch: "arm64", Purpose: Use, Layout: subnet.Default()}, Installation{Status: "protected", CIDR: subnet.DefaultCIDR, Healthy: true}); conflict != "" || problem != nil {
		t.Fatalf("healthy protected Barn install was treated as external sharing: %q", conflict)
	}
}

func TestActiveNetworkSharingUnreadableSubnetIsDistinctFromAnUnsetPreference(t *testing.T) {
	conflict, err := (Probe{Runner: unreadableSharingRunner{}}).darwinSharingConflict(context.Background(), Request{Layout: subnet.Default()}, Installation{Status: "absent"})
	if conflict != "" || !errors.Is(err, darwinnet.ErrSharingPreferencesUnreadable) {
		t.Fatalf("conflict=%q err=%v", conflict, err)
	}
}

type fakeFileInfo struct {
	name string
	size int64
	mode os.FileMode
	uid  uint32
	gid  uint32
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return f.size }
func (f fakeFileInfo) Mode() os.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return &syscall.Stat_t{Uid: f.uid, Gid: f.gid} }

type nmFakeRunner struct {
	helperGroup string
	nmcliOutput string
}

func (r nmFakeRunner) Run(_ context.Context, binary string, args ...string) (execx.Result, error) {
	command := binary + " " + strings.Join(args, " ")
	switch {
	case command == "/usr/sbin/ip -4 -o address show":
		return execx.Result{Stdout: []byte("3: barn0    inet 10.10.10.1/24 scope global barn0\n")}, nil
	case command == "/usr/sbin/ip -4 route show table all":
		return execx.Result{Stdout: []byte("10.10.10.0/24 dev barn0 proto kernel scope link src 10.10.10.1\n")}, nil
	case command == "/usr/bin/dpkg-query -S /usr/lib/qemu/qemu-bridge-helper":
		return execx.Result{Stdout: []byte("qemu-system-common: /usr/lib/qemu/qemu-bridge-helper\n")}, nil
	case command == "/usr/bin/dpkg-statoverride --list /usr/lib/qemu/qemu-bridge-helper":
		return execx.Result{Stdout: []byte("root " + r.helperGroup + " 4750 /usr/lib/qemu/qemu-bridge-helper\n")}, nil
	case command == "/usr/bin/systemctl is-active NetworkManager.service":
		return execx.Result{Stdout: []byte("active\n")}, nil
	case command == "/usr/sbin/ip -d link show dev barn0":
		return execx.Result{Stdout: []byte("3: barn0: <BROADCAST,MULTICAST,UP> link/ether 00:00:00:00:00:01 bridge\n")}, nil
	case command == linuxnet.NMCLIPath+" -t -f NAME connection show":
		return execx.Result{Stdout: []byte(r.nmcliOutput)}, nil
	default:
		return execx.Result{}, errors.New("unexpected command: " + command)
	}
}

func TestLinuxNetworkManagerPreflightChecksStateDirAndProfile(t *testing.T) {
	t.Parallel()
	gid := uint32(os.Getegid())
	group, err := user.LookupGroupId(strconv.FormatUint(uint64(gid), 10))
	if err != nil {
		t.Fatalf("lookup current group %d: %v", gid, err)
	}
	layout := subnet.Default()
	publicJSON, err := json.Marshal(linuxnet.PublicNetworkState{
		Schema:      1,
		Backend:     linuxnet.BackendNetworkManager,
		Bridge:      linuxnet.BridgeName,
		CIDR:        layout.CIDR(),
		HostAddress: layout.HostAddress(),
		DHCPEnd:     layout.DHCPEnd(),
	})
	if err != nil {
		t.Fatal(err)
	}
	bridgeConf := []byte(linuxnet.BridgeConfBlock)
	manifestJSON, err := json.Marshal(linuxnet.Manifest{
		Schema:         1,
		Bridge:         linuxnet.BridgeName,
		Family:         linuxnet.Debian,
		Backend:        linuxnet.BackendNetworkManager,
		NetworkManager: true,
		HelperPath:     "/usr/lib/qemu/qemu-bridge-helper",
		OriginalHelper: linuxnet.Override{Owner: "root", Group: group.Name, Mode: "0755"},
		CIDR:           layout.CIDR(),
		HostAddress:    layout.HostAddress(),
		DHCPEnd:        layout.DHCPEnd(),
		Files: map[string]string{
			linuxnet.PublicStatePath: fsutil.SHA256Bytes(publicJSON),
			linuxnet.BridgeConfPath:  fsutil.SHA256Bytes(bridgeConf),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"/etc/os-release":        []byte("ID=ubuntu\nID_LIKE=debian\n"),
		linuxnet.PublicStatePath: publicJSON,
		linuxnet.BridgeConfPath:  bridgeConf,
		linuxnet.StatePath:       manifestJSON,
	}
	makeProbe := func(stateDirMode os.FileMode, nmcliOut string) Probe {
		stats := map[string]os.FileInfo{
			"/":                                fakeFileInfo{name: "/", mode: os.ModeDir | 0o755},
			"/usr":                             fakeFileInfo{name: "usr", mode: os.ModeDir | 0o755},
			"/usr/lib":                         fakeFileInfo{name: "lib", mode: os.ModeDir | 0o755},
			"/usr/lib/qemu":                    fakeFileInfo{name: "qemu", mode: os.ModeDir | 0o755},
			"/usr/lib/qemu/qemu-bridge-helper": fakeFileInfo{name: "qemu-bridge-helper", mode: os.ModeSetuid | 0o750, gid: gid},
			linuxnet.PublicStateDir:            fakeFileInfo{name: "barn", mode: stateDirMode},
			linuxnet.PublicStatePath:           fakeFileInfo{name: "network.json", mode: 0o644, size: int64(len(publicJSON))},
			linuxnet.BridgeConfPath:            fakeFileInfo{name: "bridge.conf", mode: 0o644, size: int64(len(bridgeConf))},
			filepath.Dir(linuxnet.StatePath):   fakeFileInfo{name: "barn", mode: os.ModeDir | 0o700},
			linuxnet.StatePath:                 fakeFileInfo{name: "network.json", mode: 0o600, size: int64(len(manifestJSON))},
		}
		return Probe{
			Runner: nmFakeRunner{helperGroup: group.Name, nmcliOutput: nmcliOut},
			Lstat: func(path string) (os.FileInfo, error) {
				if info, ok := stats[path]; ok {
					return info, nil
				}
				return nil, os.ErrNotExist
			},
			ReadFile: func(path string) ([]byte, error) {
				if data, ok := files[path]; ok {
					return data, nil
				}
				return nil, os.ErrNotExist
			},
		}
	}

	healthy := makeProbe(os.ModeDir|0o755, "eth0\nbarn0\n").collectLinux(context.Background(), Request{OS: "linux", Layout: layout})
	if healthy.Installation.Status != "exact" || !healthy.Installation.Healthy {
		t.Fatalf("healthy NM install = %#v", healthy.Installation)
	}

	missingProfile := makeProbe(os.ModeDir|0o755, "eth0\n").collectLinux(context.Background(), Request{OS: "linux", Layout: layout})
	if missingProfile.Installation.Healthy || !strings.Contains(missingProfile.Installation.Problem, "barn0 connection") {
		t.Fatalf("missing NM barn0 profile = %#v", missingProfile.Installation)
	}

	unsafeDir := makeProbe(os.ModeDir|0o777, "eth0\nbarn0\n").collectLinux(context.Background(), Request{OS: "linux", Layout: layout})
	if unsafeDir.Installation.Status != "invalid" || !strings.Contains(unsafeDir.Installation.Problem, linuxnet.PublicStateDir) {
		t.Fatalf("unsafe /etc/barn dir = %#v", unsafeDir.Installation)
	}
}
