// Package netinfo collects the host networking a daemon publishes in its
// state record (specs/10_networking.md).
package netinfo

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/waldman/anchor/state"
)

const routeFile = "/proc/net/route"

// Inspector reads the host's interfaces and IPv4 routing table.
type Inspector struct{}

func NewInspector() Inspector { return Inspector{} }

// Inspect returns the host's published networking, or nil, nil when no
// interface qualifies.
func (Inspector) Inspect() (*state.Networking, error) {
	nics, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list interfaces: %w", err)
	}
	ifaces := make([]iface, 0, len(nics))
	for _, nic := range nics {
		addrs, err := nic.Addrs()
		if err != nil {
			return nil, fmt.Errorf("addresses of %s: %w", nic.Name, err)
		}
		ifaces = append(ifaces, iface{
			name:     nic.Name,
			up:       nic.Flags&net.FlagUp != 0,
			loopback: nic.Flags&net.FlagLoopback != 0,
			addrs:    addrs,
		})
	}

	f, err := os.Open(routeFile)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", routeFile, err)
	}
	defer f.Close()
	def, err := parseDefaultRoute(f)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", routeFile, err)
	}

	return build(ifaces, def), nil
}

type iface struct {
	name     string
	up       bool
	loopback bool
	addrs    []net.Addr
}

// build publishes the first non-link-local IPv4 address of every interface
// that is up and not a loopback, and copies the default-route interface's
// values to the "default" key. Returns nil when nothing qualifies.
func build(ifaces []iface, defaultIface string) *state.Networking {
	n := &state.Networking{IP: map[string]string{}, Prefix: map[string]int{}, Network: map[string]string{}}
	for _, i := range ifaces {
		if !i.up || i.loopback {
			continue
		}
		ipnet := firstIPv4(i.addrs)
		if ipnet == nil {
			continue
		}
		ones, _ := ipnet.Mask.Size()
		n.IP[i.name] = ipnet.IP.To4().String()
		n.Prefix[i.name] = ones
		n.Network[i.name] = fmt.Sprintf("%s/%d", ipnet.IP.Mask(ipnet.Mask).String(), ones)
	}
	if len(n.IP) == 0 {
		return nil
	}
	if ip, ok := n.IP[defaultIface]; ok {
		n.IP["default"] = ip
		n.Prefix["default"] = n.Prefix[defaultIface]
		n.Network["default"] = n.Network[defaultIface]
	}
	return n
}

func firstIPv4(addrs []net.Addr) *net.IPNet {
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || ipnet.IP.To4() == nil || ipnet.IP.IsLinkLocalUnicast() {
			continue
		}
		return ipnet
	}
	return nil
}

const rtfUp = 0x1

// parseDefaultRoute returns the interface of the IPv4 default route in a
// /proc/net/route table (destination and mask 0, route up), lowest metric
// first; "" when there is none. Lines that do not parse are skipped.
func parseDefaultRoute(r io.Reader) (string, error) {
	best, bestMetric := "", -1
	sc := bufio.NewScanner(r)
	sc.Scan() // header
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 8 {
			continue
		}
		flags, err1 := strconv.ParseUint(f[3], 16, 32)
		metric, err2 := strconv.Atoi(f[6])
		if err1 != nil || err2 != nil {
			continue
		}
		if f[1] != "00000000" || f[7] != "00000000" || flags&rtfUp == 0 {
			continue
		}
		if bestMetric == -1 || metric < bestMetric {
			best, bestMetric = f[0], metric
		}
	}
	return best, sc.Err()
}
