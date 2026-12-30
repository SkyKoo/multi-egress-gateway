package netns

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/SkyKoo/multi-egress-gateway/internal/config"
)

const (
	FilterChain = "MULTI_EGRESS_FWD"
	NATChain    = "MULTI_EGRESS_NAT"
	RawChain    = "MULTI_EGRESS_RAW"
)

// Runner abstracts external command execution for deterministic unit testing.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
}

// ExecRunner executes real host commands.
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

// FS abstracts minimal filesystem operations for netns directories and resolv.conf.
type FS interface {
	MkdirAll(path string, perm os.FileMode) error
	ReadFile(path string) ([]byte, error)
	WriteFile(path string, data []byte, perm os.FileMode) error
	Remove(path string) error
	Stat(path string) (os.FileInfo, error)
}

type osFS struct{}

func (osFS) MkdirAll(path string, perm os.FileMode) error              { return os.MkdirAll(path, perm) }
func (osFS) ReadFile(path string) ([]byte, error)                      { return os.ReadFile(path) }
func (osFS) WriteFile(path string, data []byte, perm os.FileMode) error { return os.WriteFile(path, data, perm) }
func (osFS) Remove(path string) error                                  { return os.Remove(path) }
func (osFS) Stat(path string) (os.FileInfo, error)                     { return os.Stat(path) }

// SlotStatus describes the live provisioning state of one netns-backed slot.
type SlotStatus struct {
	Name       string `json:"name"`
	NetNS      string `json:"netns"`
	HostVeth   string `json:"host_veth"`
	BindIP     string `json:"bind_ip"`
	NSExists   bool   `json:"ns_exists"`
	VethReady  bool   `json:"veth_ready"`
	ResolvFile bool   `json:"resolv_file"`
	Ready      bool   `json:"ready"`
}

// Manager declaratively reconciles Linux network namespaces, veth pairs,
// secondary NIC IPv4 addresses, per-netns DNS files, and iptables SNAT/FORWARD chains.
type Manager struct {
	runner      Runner
	fs          FS
	netnsRunDir string
	netnsEtcDir string
	ipForward   string
	checkOS     bool
}

func NewManager() *Manager {
	return &Manager{
		runner:      ExecRunner{},
		fs:          osFS{},
		netnsRunDir: "/var/run/netns",
		netnsEtcDir: "/etc/netns",
		ipForward:   "/proc/sys/net/ipv4/ip_forward",
		checkOS:     true,
	}
}

func newTestManager(r Runner, f FS, runDir, etcDir, ipFwd string) *Manager {
	return &Manager{
		runner:      r,
		fs:          f,
		netnsRunDir: runDir,
		netnsEtcDir: etcDir,
		ipForward:   ipFwd,
		checkOS:     false,
	}
}

func (m *Manager) ensureLinux() error {
	if m.checkOS && runtime.GOOS != "linux" {
		return fmt.Errorf("netns management requires Linux (current OS: %s)", runtime.GOOS)
	}
	return nil
}

// Apply idempotently ensures every configured secondary IP, netns, veth, DNS file,
// and iptables SNAT/FORWARD rule matches cfg.
func (m *Manager) Apply(ctx context.Context, cfg *config.Config) error {
	if err := m.ensureLinux(); err != nil {
		return err
	}
	if cfg == nil {
		return errors.New("config is required")
	}

	// Ensure all configured slot BindIPs exist on the host NIC so both the HTTP proxy
	// LocalAddr bind and L3 SNAT work immediately after cloud VM reboot.
	if strings.TrimSpace(cfg.NIC) != "" {
		if err := m.ensureSecondaryIPs(ctx, cfg.NIC, cfg.Slots); err != nil {
			return err
		}
	}

	if !cfg.HasNetNSSlots() {
		return nil
	}

	if err := m.ensureIPForwarding(ctx); err != nil {
		return err
	}
	if err := m.fs.MkdirAll(m.netnsRunDir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", m.netnsRunDir, err)
	}

	for _, slot := range cfg.Slots {
		if slot.NetNS == "" {
			continue
		}
		if err := m.applySlot(ctx, slot, cfg.NetNSDNS); err != nil {
			return fmt.Errorf("apply netns slot %q (%s): %w", slot.Name, slot.NetNS, err)
		}
	}

	if err := m.applyIPTables(ctx, cfg); err != nil {
		return fmt.Errorf("apply iptables rules: %w", err)
	}
	return nil
}

// Remove cleans up dedicated iptables chains, veth pairs, netns, and /etc/netns/<ns> files.
// Host NIC IP addresses are intentionally preserved to avoid disrupting other services.
func (m *Manager) Remove(ctx context.Context, cfg *config.Config) error {
	if err := m.ensureLinux(); err != nil {
		return err
	}
	if cfg == nil {
		return errors.New("config is required")
	}

	var errs []string
	if err := m.removeIPTables(ctx); err != nil {
		errs = append(errs, err.Error())
	}

	for _, slot := range cfg.Slots {
		if slot.NetNS == "" {
			continue
		}
		if slot.HostVeth != "" {
			_, _ = m.runner.Run(ctx, "ip", "link", "del", slot.HostVeth)
		}
		_, _ = m.runner.Run(ctx, "ip", "netns", "del", slot.NetNS)

		nsEtcDir := filepath.Join(m.netnsEtcDir, slot.NetNS)
		_ = m.fs.Remove(filepath.Join(nsEtcDir, "resolv.conf"))
		_ = m.fs.Remove(nsEtcDir)
	}

	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// Status reports live netns, veth, and resolv.conf readiness for all netns-backed slots.
func (m *Manager) Status(ctx context.Context, cfg *config.Config) []SlotStatus {
	if cfg == nil || !cfg.NetNSEnabled {
		return nil
	}
	var out []SlotStatus
	for _, slot := range cfg.Slots {
		if slot.NetNS == "" {
			continue
		}
		st := SlotStatus{
			Name:     slot.Name,
			NetNS:    slot.NetNS,
			HostVeth: slot.HostVeth,
			BindIP:   slot.BindIP.String(),
		}
		if !m.checkOS || runtime.GOOS == "linux" {
			if _, err := m.fs.Stat(filepath.Join(m.netnsRunDir, slot.NetNS)); err == nil {
				st.NSExists = true
			}
			if _, err := m.fs.Stat(filepath.Join(m.netnsEtcDir, slot.NetNS, "resolv.conf")); err == nil {
				st.ResolvFile = true
			}
			if st.NSExists && slot.HostVeth != "" && slot.PeerVeth != "" {
				_, hostErr := m.runner.Run(ctx, "ip", "link", "show", "dev", slot.HostVeth)
				_, peerErr := m.runner.Run(ctx, "ip", "netns", "exec", slot.NetNS, "ip", "link", "show", "dev", slot.PeerVeth)
				st.VethReady = hostErr == nil && peerErr == nil
			}
			st.Ready = st.NSExists && st.VethReady && st.ResolvFile
		}
		out = append(out, st)
	}
	return out
}

func (m *Manager) ensureSecondaryIPs(ctx context.Context, nic string, slots []config.Slot) error {
	out, err := m.runner.Run(ctx, "ip", "-4", "-o", "addr", "show", "dev", nic)
	if err != nil {
		return fmt.Errorf("inspect NIC %q addresses: %w (%s)", nic, err, out)
	}
	existing := parseNICIPv4Set(out)
	added := map[string]bool{}
	for _, slot := range slots {
		ipStr := slot.BindIP.String()
		if existing[ipStr] || added[ipStr] {
			continue
		}
		if addOut, err := m.runner.Run(ctx, "ip", "addr", "add", ipStr+"/32", "dev", nic); err != nil {
			if !strings.Contains(strings.ToLower(addOut), "file exists") {
				return fmt.Errorf("add %s/32 on %s: %w (%s)", ipStr, nic, err, addOut)
			}
		}
		added[ipStr] = true
	}
	return nil
}

func parseNICIPv4Set(ipAddrOutput string) map[string]bool {
	res := map[string]bool{}
	for _, line := range strings.Split(ipAddrOutput, "\n") {
		fields := strings.Fields(line)
		for i := 0; i < len(fields)-1; i++ {
			if fields[i] == "inet" {
				ipOnly, _, _ := strings.Cut(fields[i+1], "/")
				if addr, err := netip.ParseAddr(ipOnly); err == nil && addr.Is4() {
					res[addr.String()] = true
				}
			}
		}
	}
	return res
}

func (m *Manager) ensureIPForwarding(ctx context.Context) error {
	if data, err := m.fs.ReadFile(m.ipForward); err == nil {
		if strings.TrimSpace(string(data)) == "1" {
			return nil
		}
	}
	out, err := m.runner.Run(ctx, "sysctl", "-w", "net.ipv4.ip_forward=1")
	if err != nil {
		return fmt.Errorf("enable net.ipv4.ip_forward: %w (%s)", err, out)
	}
	return nil
}

func (m *Manager) applySlot(ctx context.Context, slot config.Slot, dnsServers []netip.Addr) error {
	if _, err := m.fs.Stat(filepath.Join(m.netnsRunDir, slot.NetNS)); err != nil {
		if out, err := m.runner.Run(ctx, "ip", "netns", "add", slot.NetNS); err != nil {
			if !strings.Contains(strings.ToLower(out), "file exists") {
				return fmt.Errorf("ip netns add %s: %w (%s)", slot.NetNS, err, out)
			}
		}
	}

	if out, err := m.runner.Run(ctx, "ip", "netns", "exec", slot.NetNS, "ip", "link", "set", "lo", "up"); err != nil {
		return fmt.Errorf("bring up lo: %w (%s)", err, out)
	}

	_, hostErr := m.runner.Run(ctx, "ip", "link", "show", "dev", slot.HostVeth)
	_, peerErr := m.runner.Run(ctx, "ip", "netns", "exec", slot.NetNS, "ip", "link", "show", "dev", slot.PeerVeth)
	if hostErr != nil || peerErr != nil {
		_, _ = m.runner.Run(ctx, "ip", "link", "del", slot.HostVeth)
		_, _ = m.runner.Run(ctx, "ip", "netns", "exec", slot.NetNS, "ip", "link", "del", slot.PeerVeth)
		if out, err := m.runner.Run(ctx, "ip", "link", "add", slot.HostVeth, "type", "veth", "peer", "name", slot.PeerVeth); err != nil {
			return fmt.Errorf("create veth %s/%s: %w (%s)", slot.HostVeth, slot.PeerVeth, err, out)
		}
		if out, err := m.runner.Run(ctx, "ip", "link", "set", slot.PeerVeth, "netns", slot.NetNS); err != nil {
			return fmt.Errorf("move %s to netns %s: %w (%s)", slot.PeerVeth, slot.NetNS, err, out)
		}
	}

	if out, err := m.runner.Run(ctx, "ip", "addr", "replace", slot.HostIP.String()+"/30", "dev", slot.HostVeth); err != nil {
		return fmt.Errorf("assign host veth IP: %w (%s)", err, out)
	}
	if out, err := m.runner.Run(ctx, "ip", "link", "set", slot.HostVeth, "up"); err != nil {
		return fmt.Errorf("bring up host veth: %w (%s)", err, out)
	}
	if out, err := m.runner.Run(ctx, "ip", "netns", "exec", slot.NetNS, "ip", "addr", "replace", slot.PeerIP.String()+"/30", "dev", slot.PeerVeth); err != nil {
		return fmt.Errorf("assign peer veth IP: %w (%s)", err, out)
	}
	if out, err := m.runner.Run(ctx, "ip", "netns", "exec", slot.NetNS, "ip", "link", "set", slot.PeerVeth, "up"); err != nil {
		return fmt.Errorf("bring up peer veth: %w (%s)", err, out)
	}
	if out, err := m.runner.Run(ctx, "ip", "netns", "exec", slot.NetNS, "ip", "route", "replace", "default", "via", slot.HostIP.String(), "dev", slot.PeerVeth); err != nil {
		return fmt.Errorf("set default route: %w (%s)", err, out)
	}

	nsEtcDir := filepath.Join(m.netnsEtcDir, slot.NetNS)
	if err := m.fs.MkdirAll(nsEtcDir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", nsEtcDir, err)
	}
	var resolv strings.Builder
	resolv.WriteString("# Managed by multi-egress-gateway\n")
	for _, dns := range dnsServers {
		resolv.WriteString("nameserver ")
		resolv.WriteString(dns.String())
		resolv.WriteByte('\n')
	}
	if err := m.fs.WriteFile(filepath.Join(nsEtcDir, "resolv.conf"), []byte(resolv.String()), 0o644); err != nil {
		return fmt.Errorf("write resolv.conf: %w", err)
	}
	return nil
}

func (m *Manager) applyIPTables(ctx context.Context, cfg *config.Config) error {
	// Ensure and reset dedicated filter chain.
	_, _ = m.runner.Run(ctx, "iptables", "-w", "5", "-N", FilterChain)
	if out, err := m.runner.Run(ctx, "iptables", "-w", "5", "-F", FilterChain); err != nil {
		return fmt.Errorf("flush %s: %w (%s)", FilterChain, err, out)
	}
	if _, err := m.runner.Run(ctx, "iptables", "-w", "5", "-C", "FORWARD", "-j", FilterChain); err != nil {
		if out, err := m.runner.Run(ctx, "iptables", "-w", "5", "-I", "FORWARD", "1", "-j", FilterChain); err != nil {
			return fmt.Errorf("hook %s into FORWARD: %w (%s)", FilterChain, err, out)
		}
	}

	// Ensure and reset dedicated nat chain.
	_, _ = m.runner.Run(ctx, "iptables", "-w", "5", "-t", "nat", "-N", NATChain)
	if out, err := m.runner.Run(ctx, "iptables", "-w", "5", "-t", "nat", "-F", NATChain); err != nil {
		return fmt.Errorf("flush %s: %w (%s)", NATChain, err, out)
	}
	if _, err := m.runner.Run(ctx, "iptables", "-w", "5", "-t", "nat", "-C", "POSTROUTING", "-j", NATChain); err != nil {
		if out, err := m.runner.Run(ctx, "iptables", "-w", "5", "-t", "nat", "-I", "POSTROUTING", "1", "-j", NATChain); err != nil {
			return fmt.Errorf("hook %s into POSTROUTING: %w (%s)", NATChain, err, out)
		}
	}

	// On Docker 28+, raw PREROUTING drops traffic arriving on non-bridge interfaces
	// destined for container bridge IPs. When InternalAllowCIDR is explicitly set,
	// accept strictly-scoped veth -> allowed CIDR packets ahead of Docker's raw rule
	// (leaving external NIC traffic protected and conntrack enabled).
	if len(cfg.InternalAllowCIDR) > 0 {
		_, _ = m.runner.Run(ctx, "iptables", "-w", "5", "-t", "raw", "-N", RawChain)
		if out, err := m.runner.Run(ctx, "iptables", "-w", "5", "-t", "raw", "-F", RawChain); err != nil {
			return fmt.Errorf("flush %s: %w (%s)", RawChain, err, out)
		}
		if _, err := m.runner.Run(ctx, "iptables", "-w", "5", "-t", "raw", "-C", "PREROUTING", "-j", RawChain); err != nil {
			if out, err := m.runner.Run(ctx, "iptables", "-w", "5", "-t", "raw", "-I", "PREROUTING", "1", "-j", RawChain); err != nil {
				return fmt.Errorf("hook %s into raw PREROUTING: %w (%s)", RawChain, err, out)
			}
		}
	} else {
		m.removeRawChain(ctx)
	}

	for _, slot := range cfg.Slots {
		if slot.NetNS == "" {
			continue
		}
		peerCIDR := slot.PeerIP.String() + "/32"

		// Block link-local and cloud instance metadata (169.254.169.254) from inside netns.
		if out, err := m.runner.Run(ctx, "iptables", "-w", "5", "-A", FilterChain,
			"-i", slot.HostVeth, "-d", "169.254.0.0/16", "-j", "DROP"); err != nil {
			return fmt.Errorf("add metadata drop for %s: %w (%s)", slot.Name, err, out)
		}

		// Optional allow-listed internal subnets (e.g. local Docker callback endpoints).
		for _, cidr := range cfg.InternalAllowCIDR {
			cidrStr := cidr.String()
			if out, err := m.runner.Run(ctx, "iptables", "-w", "5", "-t", "raw", "-A", RawChain,
				"-i", slot.HostVeth, "-s", peerCIDR, "-d", cidrStr, "-j", "ACCEPT"); err != nil {
				return fmt.Errorf("add raw internal accept for %s: %w (%s)", slot.Name, err, out)
			}
			if out, err := m.runner.Run(ctx, "iptables", "-w", "5", "-A", FilterChain,
				"-i", slot.HostVeth, "-s", peerCIDR, "-d", cidrStr, "-j", "ACCEPT"); err != nil {
				return fmt.Errorf("add internal forward out for %s: %w (%s)", slot.Name, err, out)
			}
			if out, err := m.runner.Run(ctx, "iptables", "-w", "5", "-A", FilterChain,
				"-o", slot.HostVeth, "-s", cidrStr, "-d", peerCIDR,
				"-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "ACCEPT"); err != nil {
				return fmt.Errorf("add internal forward return for %s: %w (%s)", slot.Name, err, out)
			}
			// MASQUERADE internal callbacks so multi-homed containers never hit asymmetric routing / rp_filter drops.
			if out, err := m.runner.Run(ctx, "iptables", "-w", "5", "-t", "nat", "-A", NATChain,
				"-s", peerCIDR, "-d", cidrStr, "!", "-o", cfg.NIC, "-j", "MASQUERADE"); err != nil {
				return fmt.Errorf("add internal masquerade for %s: %w (%s)", slot.Name, err, out)
			}
		}

		// Allow outbound internet traffic through primary NIC and return traffic.
		if out, err := m.runner.Run(ctx, "iptables", "-w", "5", "-A", FilterChain,
			"-i", slot.HostVeth, "-o", cfg.NIC, "-s", peerCIDR, "-j", "ACCEPT"); err != nil {
			return fmt.Errorf("add egress forward out for %s: %w (%s)", slot.Name, err, out)
		}
		if out, err := m.runner.Run(ctx, "iptables", "-w", "5", "-A", FilterChain,
			"-i", cfg.NIC, "-o", slot.HostVeth, "-d", peerCIDR,
			"-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "ACCEPT"); err != nil {
			return fmt.Errorf("add egress forward return for %s: %w (%s)", slot.Name, err, out)
		}
		// Default-deny lateral forwarding out of netns onto any other interface.
		if out, err := m.runner.Run(ctx, "iptables", "-w", "5", "-A", FilterChain,
			"-i", slot.HostVeth, "-j", "DROP"); err != nil {
			return fmt.Errorf("add default drop for %s: %w (%s)", slot.Name, err, out)
		}

		// SNAT all outbound packets (TCP, UDP, QUIC, ICMP) to the slot's secondary private IP.
		if out, err := m.runner.Run(ctx, "iptables", "-w", "5", "-t", "nat", "-A", NATChain,
			"-s", peerCIDR, "-o", cfg.NIC, "-j", "SNAT", "--to-source", slot.BindIP.String()); err != nil {
			return fmt.Errorf("add SNAT for %s: %w (%s)", slot.Name, err, out)
		}
	}
	return nil
}

func (m *Manager) removeIPTables(ctx context.Context) error {
	for i := 0; i < 8; i++ {
		if _, err := m.runner.Run(ctx, "iptables", "-w", "5", "-D", "FORWARD", "-j", FilterChain); err != nil {
			break
		}
	}
	_, _ = m.runner.Run(ctx, "iptables", "-w", "5", "-F", FilterChain)
	_, _ = m.runner.Run(ctx, "iptables", "-w", "5", "-X", FilterChain)

	for i := 0; i < 8; i++ {
		if _, err := m.runner.Run(ctx, "iptables", "-w", "5", "-t", "nat", "-D", "POSTROUTING", "-j", NATChain); err != nil {
			break
		}
	}
	_, _ = m.runner.Run(ctx, "iptables", "-w", "5", "-t", "nat", "-F", NATChain)
	_, _ = m.runner.Run(ctx, "iptables", "-w", "5", "-t", "nat", "-X", NATChain)
	m.removeRawChain(ctx)
	return nil
}

func (m *Manager) removeRawChain(ctx context.Context) {
	for i := 0; i < 8; i++ {
		if _, err := m.runner.Run(ctx, "iptables", "-w", "5", "-t", "raw", "-D", "PREROUTING", "-j", RawChain); err != nil {
			break
		}
	}
	_, _ = m.runner.Run(ctx, "iptables", "-w", "5", "-t", "raw", "-F", RawChain)
	_, _ = m.runner.Run(ctx, "iptables", "-w", "5", "-t", "raw", "-X", RawChain)
}
