package netinfo

import (
	"net"
	"reflect"
	"strings"
	"testing"

	"github.com/waldman/anchor/state"
)

// /proc/net/route: Destination, Gateway and Mask are little-endian hex.
const routeHeader = "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n"

func TestParseDefaultRoute(t *testing.T) {
	tests := []struct {
		name  string
		table string
		want  string
	}{
		{
			name: "single default",
			table: routeHeader +
				"eth0\t00000000\t0101000A\t0003\t0\t0\t100\t00000000\t0\t0\t0\n" +
				"eth0\t0001000A\t00000000\t0001\t0\t0\t100\t00FFFFFF\t0\t0\t0\n",
			want: "eth0",
		},
		{
			name: "lowest metric wins",
			table: routeHeader +
				"wlan0\t00000000\t0101A8C0\t0003\t0\t0\t600\t00000000\t0\t0\t0\n" +
				"eth1\t00000000\t013210AC\t0003\t0\t0\t100\t00000000\t0\t0\t0\n",
			want: "eth1",
		},
		{
			name: "route not up is ignored",
			table: routeHeader +
				"eth0\t00000000\t0101000A\t0002\t0\t0\t100\t00000000\t0\t0\t0\n",
			want: "",
		},
		{
			name: "no default route",
			table: routeHeader +
				"eth0\t0001000A\t00000000\t0001\t0\t0\t100\t00FFFFFF\t0\t0\t0\n",
			want: "",
		},
		{
			name:  "malformed lines are skipped",
			table: routeHeader + "garbage\n\neth0\t00000000\t0101000A\t0003\t0\t0\t100\t00000000\t0\t0\t0\n",
			want:  "eth0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseDefaultRoute(strings.NewReader(tt.table))
			if err != nil {
				t.Fatalf("parseDefaultRoute: %v", err)
			}
			if got != tt.want {
				t.Errorf("default interface = %q, want %q", got, tt.want)
			}
		})
	}
}

func cidr(t *testing.T, s string) net.Addr {
	t.Helper()
	ip, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatal(err)
	}
	return &net.IPNet{IP: ip, Mask: n.Mask}
}

func TestBuild(t *testing.T) {
	ifaces := []iface{
		{name: "lo", up: true, loopback: true, addrs: []net.Addr{cidr(t, "127.0.0.1/8")}},
		{name: "eth0", up: true, addrs: []net.Addr{
			cidr(t, "169.254.10.1/16"), // link-local: skipped
			cidr(t, "10.0.1.15/24"),
			cidr(t, "10.0.1.99/24"), // secondary: ignored
		}},
		{name: "eth1", up: true, addrs: []net.Addr{
			cidr(t, "fd00:50::15/64"), // IPv6: not published
			cidr(t, "192.168.50.15/22"),
		}},
		{name: "eth2", up: false, addrs: []net.Addr{cidr(t, "172.16.0.5/24")}}, // down
		{name: "eth3", up: true, addrs: []net.Addr{cidr(t, "fe80::1/64")}},     // no IPv4
		{name: "docker0", up: true, addrs: []net.Addr{cidr(t, "172.17.0.1/16")}},
	}

	got := build(ifaces, "eth0")

	want := &state.Networking{
		IP: map[string]string{
			"default": "10.0.1.15", "eth0": "10.0.1.15", "eth1": "192.168.50.15", "docker0": "172.17.0.1",
		},
		Prefix: map[string]int{
			"default": 24, "eth0": 24, "eth1": 22, "docker0": 16,
		},
		Network: map[string]string{
			"default": "10.0.1.0/24", "eth0": "10.0.1.0/24", "eth1": "192.168.48.0/22", "docker0": "172.17.0.0/16",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("build =\n%+v\nwant\n%+v", got, want)
	}
}

func TestBuild_DefaultInterfaceWithoutAddress_NoDefaultKey(t *testing.T) {
	ifaces := []iface{
		{name: "eth0", up: true, addrs: []net.Addr{cidr(t, "10.0.1.15/24")}},
		{name: "tun0", up: true, addrs: []net.Addr{cidr(t, "fe80::1/64")}},
	}
	got := build(ifaces, "tun0")
	if _, ok := got.IP["default"]; ok {
		t.Errorf("default key present for an interface with no IPv4: %+v", got)
	}
	if len(got.IP) != 1 || len(got.Prefix) != 1 || len(got.Network) != 1 {
		t.Errorf("maps must hold exactly eth0: %+v", got)
	}
}

func TestBuild_NoDefaultRoute_NoDefaultKey(t *testing.T) {
	got := build([]iface{{name: "eth0", up: true, addrs: []net.Addr{cidr(t, "10.0.1.15/24")}}}, "")
	if _, ok := got.IP["default"]; ok {
		t.Errorf("default key present without a default route: %+v", got)
	}
}

func TestBuild_NothingQualifies_Nil(t *testing.T) {
	ifaces := []iface{
		{name: "lo", up: true, loopback: true, addrs: []net.Addr{cidr(t, "127.0.0.1/8")}},
	}
	if got := build(ifaces, ""); got != nil {
		t.Errorf("build = %+v, want nil", got)
	}
}

// The real inspector must run on any Linux host (CI included) without error.
func TestInspector_RealHost(t *testing.T) {
	n, err := NewInspector().Inspect()
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if n == nil {
		t.Skip("no non-loopback IPv4 interface on this host")
	}
	for k := range n.IP {
		if _, ok := n.Prefix[k]; !ok {
			t.Errorf("key %q in ip but not in prefix", k)
		}
		if _, ok := n.Network[k]; !ok {
			t.Errorf("key %q in ip but not in network", k)
		}
	}
}
