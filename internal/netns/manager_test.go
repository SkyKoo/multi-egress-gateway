package netns

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SkyKoo/multi-egress-gateway/internal/config"
)

type fakeRunner struct {
	cmds      []string
	responses map[string]fakeResp
}

type fakeResp struct {
	out string
	err error
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	key := name + " " + strings.Join(args, " ")
	f.cmds = append(f.cmds, key)
	if r, ok := f.responses[key]; ok {
		return r.out, r.err
	}
	return "", nil
}

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	base := netip.MustParsePrefix("10.200.0.0/16")
	slots, err := config.ParseSlots("slot-1:18101:198.51.100.11:egress-1,slot-2:18102:198.51.100.12:egress-2", base, true)
	if err != nil {
		t.Fatalf("ParseSlots: %v", err)
	}
	return &config.Config{
		ListenHost:        "127.0.0.1",
		HealthAddr:        "127.0.0.1:18090",
		NIC:               "eth0",
		AuthUser:          "u",
		AuthPass:          "p",
		DialTimeout:       10 * time.Second,
		NetNSEnabled:      true,
		NetNSCIDRBase:     base,
		NetNSDNS:          []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("8.8.8.8")},
		InternalAllowCIDR: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
		Slots:             slots,
	}
}

func TestApplyCreatesNetnsVethIPTablesAndResolv(t *testing.T) {
	tmp := t.TempDir()
	runDir := filepath.Join(tmp, "run-netns")
	etcDir := filepath.Join(tmp, "etc-netns")
	ipFwd := filepath.Join(tmp, "ip_forward")
	if err := os.WriteFile(ipFwd, []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runner := &fakeRunner{
		responses: map[string]fakeResp{
			"ip -4 -o addr show dev eth0": {
				out: "2: eth0    inet 198.51.100.11/24 brd 198.51.100.255 scope global eth0",
			},
			"ip link show dev meg1h":                                        {err: errors.New("does not exist")},
			"ip link show dev meg2h":                                        {err: errors.New("does not exist")},
			"iptables -w 5 -C FORWARD -j MULTI_EGRESS_FWD":                  {err: errors.New("no chain")},
			"iptables -w 5 -t nat -C POSTROUTING -j MULTI_EGRESS_NAT":       {err: errors.New("no chain")},
			"iptables -w 5 -t raw -C PREROUTING -j MULTI_EGRESS_RAW":        {err: errors.New("no chain")},
		},
	}

	mgr := newTestManager(runner, osFS{}, runDir, etcDir, ipFwd)
	cfg := testConfig(t)
	if err := mgr.Apply(context.Background(), cfg); err != nil {
		t.Fatalf("Apply failed: %v", err)
	}

	joined := strings.Join(runner.cmds, "\n")
	// 198.51.100.11 already on eth0 -> must NOT be added; 198.51.100.12 missing -> MUST be added.
	if strings.Contains(joined, "ip addr add 198.51.100.11/32 dev eth0") {
		t.Fatalf("should not re-add existing IP 198.51.100.11:\n%s", joined)
	}
	wantSubstrings := []string{
		"ip addr add 198.51.100.12/32 dev eth0",
		"sysctl -w net.ipv4.ip_forward=1",
		"ip netns add egress-1",
		"ip netns exec egress-1 ip link set lo up",
		"ip link add meg1h type veth peer name meg1n",
		"ip link set meg1n netns egress-1",
		"ip addr replace 10.200.0.1/30 dev meg1h",
		"ip netns exec egress-1 ip route replace default via 10.200.0.1 dev meg1n",
		"iptables -w 5 -I FORWARD 1 -j MULTI_EGRESS_FWD",
		"iptables -w 5 -t nat -I POSTROUTING 1 -j MULTI_EGRESS_NAT",
		"iptables -w 5 -t raw -I PREROUTING 1 -j MULTI_EGRESS_RAW",
		"iptables -w 5 -t raw -A MULTI_EGRESS_RAW -i meg1h -s 10.200.0.2/32 -d 192.0.2.0/24 -j ACCEPT",
		"iptables -w 5 -A MULTI_EGRESS_FWD -i meg1h -d 169.254.0.0/16 -j DROP",
		"iptables -w 5 -t nat -A MULTI_EGRESS_NAT -s 10.200.0.2/32 -d 192.0.2.0/24 ! -o eth0 -j MASQUERADE",
		"iptables -w 5 -t nat -A MULTI_EGRESS_NAT -s 10.200.0.2/32 -o eth0 -j SNAT --to-source 198.51.100.11",
		"iptables -w 5 -t nat -A MULTI_EGRESS_NAT -s 10.200.0.6/32 -o eth0 -j SNAT --to-source 198.51.100.12",
		"iptables -w 5 -A MULTI_EGRESS_FWD -i meg2h -j DROP",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(joined, want) {
			t.Errorf("expected command %q not found in:\n%s", want, joined)
		}
	}

	resolvBytes, err := os.ReadFile(filepath.Join(etcDir, "egress-1", "resolv.conf"))
	if err != nil {
		t.Fatalf("read resolv.conf: %v", err)
	}
	if !strings.Contains(string(resolvBytes), "nameserver 1.1.1.1\nnameserver 8.8.8.8\n") {
		t.Fatalf("unexpected resolv.conf: %q", string(resolvBytes))
	}
}

func TestApplySkipsSysctlWhenAlreadyEnabled(t *testing.T) {
	tmp := t.TempDir()
	ipFwd := filepath.Join(tmp, "ip_forward")
	if err := os.WriteFile(ipFwd, []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{responses: map[string]fakeResp{}}
	mgr := newTestManager(runner, osFS{}, filepath.Join(tmp, "run"), filepath.Join(tmp, "etc"), ipFwd)
	if err := mgr.Apply(context.Background(), testConfig(t)); err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	for _, c := range runner.cmds {
		if strings.HasPrefix(c, "sysctl ") {
			t.Fatalf("expected sysctl to be skipped when ip_forward=1, got %q", c)
		}
	}
}

func TestRemoveAndStatus(t *testing.T) {
	tmp := t.TempDir()
	runDir := filepath.Join(tmp, "run")
	etcDir := filepath.Join(tmp, "etc")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "egress-1"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(etcDir, "egress-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(etcDir, "egress-1", "resolv.conf"), []byte("nameserver 1.1.1.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runner := &fakeRunner{responses: map[string]fakeResp{
		"iptables -w 5 -D FORWARD -j MULTI_EGRESS_FWD":            {err: errors.New("done")},
		"iptables -w 5 -t nat -D POSTROUTING -j MULTI_EGRESS_NAT": {err: errors.New("done")},
	}}
	mgr := newTestManager(runner, osFS{}, runDir, etcDir, filepath.Join(tmp, "ip_forward"))
	cfg := testConfig(t)

	statuses := mgr.Status(context.Background(), cfg)
	if len(statuses) != 2 || !statuses[0].Ready || statuses[1].Ready {
		t.Fatalf("unexpected status: %+v", statuses)
	}

	if err := mgr.Remove(context.Background(), cfg); err != nil {
		t.Fatalf("Remove failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(etcDir, "egress-1", "resolv.conf")); !os.IsNotExist(err) {
		t.Fatalf("expected resolv.conf to be removed")
	}
	joined := strings.Join(runner.cmds, "\n")
	if !strings.Contains(joined, "ip netns del egress-1") || !strings.Contains(joined, "ip link del meg1h") {
		t.Fatalf("expected cleanup commands in:\n%s", joined)
	}
	if strings.Contains(joined, "ip addr del") {
		t.Fatalf("Remove must not delete host NIC IPs:\n%s", joined)
	}
}
