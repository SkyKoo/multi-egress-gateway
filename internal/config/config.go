package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	slotNameRe  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
	netnsNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
	nicNameRe   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,14}$`)
)

// Slot describes one isolated outbound IPv4 egress lane.
// ProxyPort serves authenticated HTTP/HTTPS CONNECT traffic bound to BindIP.
// Optional NetNS provisions a transparent Linux L3 network namespace + veth + SNAT
// so TCP and UDP/QUIC (HTTP/3) workloads exit via BindIP without --proxy-server.
type Slot struct {
	Index     int
	Name      string
	ProxyPort int
	BindIP    net.IP
	NetNS     string
	HostVeth  string
	PeerVeth  string
	HostIP    netip.Addr
	PeerIP    netip.Addr
}

type Config struct {
	ListenHost        string
	HealthAddr        string
	NIC               string
	AuthUser          string
	AuthPass          string
	DialTimeout       time.Duration
	NetNSEnabled      bool
	NetNSCIDRBase     netip.Prefix
	NetNSDNS          []netip.Addr
	InternalAllowCIDR []netip.Prefix
	Slots             []Slot
}

func EnvOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func ParseBoolEnv(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// ParseSlots parses comma-separated slot specs of the form:
//
//	<name>:<port>:<bind_ipv4>[:<netns_name>]
func ParseSlots(raw string, cidrBase netip.Prefix, netnsEnabled bool) ([]Slot, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("slots must not be empty")
	}
	seenNames := map[string]bool{}
	seenPorts := map[int]bool{}
	seenNS := map[string]bool{}

	var out []Slot
	idx := 0
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		parts := strings.Split(item, ":")
		if len(parts) != 3 && len(parts) != 4 {
			return nil, fmt.Errorf("invalid slot %q (expected name:port:bind_ipv4[:netns])", item)
		}
		name := strings.TrimSpace(parts[0])
		if !slotNameRe.MatchString(name) {
			return nil, fmt.Errorf("invalid slot name %q", name)
		}
		if seenNames[name] {
			return nil, fmt.Errorf("duplicate slot name %q", name)
		}
		port, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("invalid proxy port in slot %q", item)
		}
		if seenPorts[port] {
			return nil, fmt.Errorf("duplicate proxy port %d", port)
		}
		bindIP := net.ParseIP(strings.TrimSpace(parts[2])).To4()
		if bindIP == nil {
			return nil, fmt.Errorf("invalid IPv4 bind address in slot %q", item)
		}
		ns := ""
		if len(parts) == 4 {
			ns = strings.TrimSpace(parts[3])
			if ns != "" {
				if !netnsNameRe.MatchString(ns) {
					return nil, fmt.Errorf("invalid netns name %q in slot %q", ns, name)
				}
				if seenNS[ns] {
					return nil, fmt.Errorf("duplicate netns name %q", ns)
				}
				seenNS[ns] = true
			}
		}

		idx++
		s := Slot{
			Index:     idx,
			Name:      name,
			ProxyPort: port,
			BindIP:    bindIP,
			NetNS:     ns,
		}
		if netnsEnabled && ns != "" {
			hostIP, peerIP, err := allocatePointToPoint(cidrBase, idx)
			if err != nil {
				return nil, fmt.Errorf("slot %q: %w", name, err)
			}
			// Linux IFNAMSIZ is 15 bytes; keep names short and deterministic.
			s.HostVeth = fmt.Sprintf("meg%dh", idx)
			s.PeerVeth = fmt.Sprintf("meg%dn", idx)
			s.HostIP = hostIP
			s.PeerIP = peerIP
		}

		seenNames[name] = true
		seenPorts[port] = true
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, errors.New("no valid slots configured")
	}
	return out, nil
}

// allocatePointToPoint carves a deterministic /30 from an IPv4 base prefix for 1-based slot index.
// For base 10.200.0.0/16: slot 1 -> 10.200.0.1 / 10.200.0.2, slot 2 -> 10.200.0.5 / 10.200.0.6, etc.
func allocatePointToPoint(base netip.Prefix, slotIndex int) (netip.Addr, netip.Addr, error) {
	if !base.IsValid() || !base.Addr().Is4() || base.Bits() > 28 {
		return netip.Addr{}, netip.Addr{}, fmt.Errorf("netns CIDR base %q must be an IPv4 prefix /28 or larger", base.String())
	}
	masked := base.Masked().Addr().As4()
	baseU32 := uint32(masked[0])<<24 | uint32(masked[1])<<16 | uint32(masked[2])<<8 | uint32(masked[3])
	offset := uint32(slotIndex-1) * 4
	hostU32 := baseU32 + offset + 1
	peerU32 := baseU32 + offset + 2
	hostAddr := u32ToAddr(hostU32)
	peerAddr := u32ToAddr(peerU32)
	if !base.Contains(hostAddr) || !base.Contains(peerAddr) {
		return netip.Addr{}, netip.Addr{}, fmt.Errorf("netns CIDR base %q exhausted at slot %d", base.String(), slotIndex)
	}
	return hostAddr, peerAddr, nil
}

func u32ToAddr(v uint32) netip.Addr {
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

func ParseDNSList(raw string) ([]netip.Addr, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("8.8.8.8")}, nil
	}
	var out []netip.Addr
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		addr, err := netip.ParseAddr(item)
		if err != nil || !addr.Is4() {
			return nil, fmt.Errorf("invalid IPv4 DNS server %q", item)
		}
		out = append(out, addr)
	}
	if len(out) == 0 {
		return nil, errors.New("DNS list must contain at least one IPv4 address")
	}
	return out, nil
}

func ParseCIDRList(raw string) ([]netip.Prefix, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var out []netip.Prefix
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		pfx, err := netip.ParsePrefix(item)
		if err != nil || !pfx.Addr().Is4() {
			return nil, fmt.Errorf("invalid IPv4 CIDR %q", item)
		}
		out = append(out, pfx.Masked())
	}
	return out, nil
}

func (c *Config) Validate(requireAuth, requireNIC bool) error {
	if net.ParseIP(strings.TrimSpace(c.ListenHost)).To4() == nil {
		return fmt.Errorf("listen-host must be a valid IPv4 address, got %q", c.ListenHost)
	}
	if c.HealthAddr != "" {
		h, p, err := net.SplitHostPort(c.HealthAddr)
		if err != nil || net.ParseIP(h).To4() == nil {
			return fmt.Errorf("health-addr must be ipv4:port, got %q", c.HealthAddr)
		}
		if pn, err := strconv.Atoi(p); err != nil || pn < 1 || pn > 65535 {
			return fmt.Errorf("invalid port in health-addr %q", c.HealthAddr)
		}
	}
	if requireAuth {
		if strings.TrimSpace(c.AuthUser) == "" || strings.TrimSpace(c.AuthPass) == "" {
			return errors.New("auth-user and auth-pass are required")
		}
	}
	if c.DialTimeout <= 0 {
		return errors.New("dial-timeout must be positive")
	}
	if requireNIC || c.NetNSEnabled {
		if !nicNameRe.MatchString(strings.TrimSpace(c.NIC)) {
			return fmt.Errorf("nic must be a valid network interface name when netns is enabled, got %q", c.NIC)
		}
	}
	if len(c.Slots) == 0 {
		return errors.New("at least one egress slot is required")
	}
	return nil
}

func (c *Config) HasNetNSSlots() bool {
	if !c.NetNSEnabled {
		return false
	}
	for _, s := range c.Slots {
		if s.NetNS != "" {
			return true
		}
	}
	return false
}
