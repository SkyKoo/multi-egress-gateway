package config

import (
	"net/netip"
	"testing"
	"time"
)

func TestParseSlotsWithAndWithoutNetNS(t *testing.T) {
	base := netip.MustParsePrefix("10.200.0.0/16")
	slots, err := ParseSlots("slot-1:22611:10.0.0.101:egress-slot-1,slot-2:22612:10.0.0.102:egress-slot-2,slot-3:22613:10.0.0.103", base, true)
	if err != nil {
		t.Fatalf("ParseSlots failed: %v", err)
	}
	if len(slots) != 3 {
		t.Fatalf("expected 3 slots, got %d", len(slots))
	}
	if slots[0].HostIP.String() != "10.200.0.1" || slots[0].PeerIP.String() != "10.200.0.2" {
		t.Fatalf("unexpected slot 1 p2p IPs: %s / %s", slots[0].HostIP, slots[0].PeerIP)
	}
	if slots[1].HostIP.String() != "10.200.0.5" || slots[1].PeerIP.String() != "10.200.0.6" {
		t.Fatalf("unexpected slot 2 p2p IPs: %s / %s", slots[1].HostIP, slots[1].PeerIP)
	}
	if slots[0].HostVeth != "meg1h" || slots[0].PeerVeth != "meg1n" {
		t.Fatalf("unexpected veth names: %s / %s", slots[0].HostVeth, slots[0].PeerVeth)
	}
	if slots[2].NetNS != "" || slots[2].HostIP.IsValid() {
		t.Fatalf("slot 3 without netns should not allocate p2p IPs")
	}
}

func TestParseSlotsValidationErrors(t *testing.T) {
	base := netip.MustParsePrefix("10.200.0.0/16")
	bad := []string{
		"",
		"only-two:22611",
		"bad/name:22611:10.0.0.1",
		"s1:99999:10.0.0.1",
		"s1:22611:not-an-ip",
		"s1:22611:10.0.0.1:bad;ns",
		"s1:22611:10.0.0.1,s1:22612:10.0.0.2",
		"s1:22611:10.0.0.1,s2:22611:10.0.0.2",
		"s1:22611:10.0.0.1:ns1,s2:22612:10.0.0.2:ns1",
	}
	for _, spec := range bad {
		if _, err := ParseSlots(spec, base, true); err == nil {
			t.Fatalf("expected error for invalid slot spec %q", spec)
		}
	}
}

func TestValidateConfig(t *testing.T) {
	base := netip.MustParsePrefix("10.200.0.0/16")
	slots, _ := ParseSlots("s1:22611:10.0.0.10:egress-s1", base, true)
	cfg := Config{
		ListenHost:    "127.0.0.1",
		HealthAddr:    "127.0.0.1:22610",
		NIC:           "eth0",
		AuthUser:      "u",
		AuthPass:      "p",
		DialTimeout:   15 * time.Second,
		NetNSEnabled:  true,
		NetNSCIDRBase: base,
		Slots:         slots,
	}
	if err := cfg.Validate(true, false); err != nil {
		t.Fatalf("expected valid config, got %v", err)
	}
	cfg.AuthPass = ""
	if err := cfg.Validate(true, false); err == nil {
		t.Fatal("expected error when auth pass is empty")
	}
	cfg.AuthPass = "p"
	cfg.NIC = "bad nic"
	if err := cfg.Validate(true, false); err == nil {
		t.Fatal("expected error for invalid NIC name")
	}
}
