package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/SkyKoo/multi-egress-gateway/internal/config"
	"github.com/SkyKoo/multi-egress-gateway/internal/health"
	"github.com/SkyKoo/multi-egress-gateway/internal/netns"
	"github.com/SkyKoo/multi-egress-gateway/internal/proxy"
)

const usageText = `multi-egress-gateway - Multi-IP HTTP CONNECT proxy + Linux L3 netns/SNAT egress gateway

Usage:
  multi-egress-gateway <command> [flags]

Commands:
  serve         Run multi-port HTTP/HTTPS CONNECT proxies and /healthz + /status
                (also reconciles netns/veth/SNAT on startup when EGRESS_NETNS_ENABLED=true)
  apply-netns   Idempotently provision secondary /32 NIC IPs, Linux netns, veth, DNS, and iptables SNAT
  remove-netns  Remove managed iptables chains, veth pairs, netns, and /etc/netns/<name> files
  status        Check configured netns readiness on this host (exits 1 if any netns slot is not ready)
  help          Show this help text

Flags (env var defaults):
  --slots               EGRESS_SLOTS               Required. Comma-separated <name>:<port>:<bind_ipv4>[:<netns>]
  --listen-host         EGRESS_LISTEN_HOST         Proxy listener bind IPv4 (default: 127.0.0.1)
  --health-addr         EGRESS_HEALTH_ADDR         Health/status listen ipv4:port, empty disables (default: 127.0.0.1:18090)
  --auth-user           EGRESS_AUTH_USER           Proxy Basic Auth username (required for serve)
  --auth-pass           EGRESS_AUTH_PASS           Proxy Basic Auth password (required for serve)
  --dial-timeout        EGRESS_DIAL_TIMEOUT        Upstream TCP dial timeout (default: 15s)
  --netns-enabled       EGRESS_NETNS_ENABLED       Enable Linux netns/veth/SNAT management (default: false)
  --nic                 EGRESS_NIC                 Host outbound interface for /32 IPs and SNAT (required with netns)
  --netns-cidr-base     EGRESS_NETNS_CIDR_BASE     IPv4 prefix for deterministic /30 veth pairs (default: 10.200.0.0/16)
  --netns-dns           EGRESS_NETNS_DNS           Comma-separated IPv4 DNS servers inside netns (default: 1.1.1.1,8.8.8.8)
  --internal-allow-cidr EGRESS_INTERNAL_ALLOW_CIDR Optional comma-separated IPv4 CIDRs reachable from netns

Side effects:
  apply-netns / serve (with netns): creates /var/run/netns/<name>, /etc/netns/<name>/resolv.conf,
  host/peer veth interfaces, missing /32 NIC IPs, and iptables chains MULTI_EGRESS_FWD & MULTI_EGRESS_NAT.
  remove-netns preserves host NIC IP addresses.

Exit codes:
  0  Success
  1  Runtime, network, or netns readiness error
  2  Invalid arguments or configuration

Examples:
  multi-egress-gateway serve
  multi-egress-gateway apply-netns
  multi-egress-gateway status
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stdout, usageText)
		return 0
	}
	cmd := args[0]
	switch cmd {
	case "-h", "--help", "help":
		fmt.Fprint(stdout, usageText)
		return 0
	case "serve", "apply-netns", "remove-netns", "status":
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", cmd, usageText)
		return 2
	}

	cfg, showHelp, err := parseFlags(cmd, args[1:], stderr)
	if showHelp {
		fmt.Fprint(stdout, usageText)
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "configuration error: %v\n", err)
		return 2
	}

	switch cmd {
	case "serve":
		if err := cfg.Validate(true, false); err != nil {
			fmt.Fprintf(stderr, "configuration error: %v\n", err)
			return 2
		}
		if err := runServe(cfg); err != nil {
			fmt.Fprintf(stderr, "serve failed: %v\n", err)
			return 1
		}
		return 0
	case "apply-netns":
		cfg.NetNSEnabled = true
		if err := cfg.Validate(false, true); err != nil {
			fmt.Fprintf(stderr, "configuration error: %v\n", err)
			return 2
		}
		if err := netns.NewManager().Apply(context.Background(), cfg); err != nil {
			fmt.Fprintf(stderr, "apply-netns failed: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "applied %d egress slot(s) on %s\n", len(cfg.Slots), cfg.NIC)
		return 0
	case "remove-netns":
		cfg.NetNSEnabled = true
		if err := netns.NewManager().Remove(context.Background(), cfg); err != nil {
			fmt.Fprintf(stderr, "remove-netns failed: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "removed managed netns/veth/iptables resources for %d slot(s)\n", len(cfg.Slots))
		return 0
	case "status":
		cfg.NetNSEnabled = true
		statuses := netns.NewManager().Status(context.Background(), cfg)
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{
			"slots": statuses,
		})
		for _, st := range statuses {
			if !st.Ready {
				return 1
			}
		}
		return 0
	default:
		return 2
	}
}

func parseFlags(cmd string, args []string, stderr io.Writer) (*config.Config, bool, error) {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		slotsRaw      string
		listenHost    string
		healthAddr    string
		authUser      string
		authPass      string
		dialTimeout   time.Duration
		netnsEnabled  bool
		nic           string
		cidrBaseRaw   string
		dnsRaw        string
		allowCIDRRaw  string
	)

	defaultTimeout := 15 * time.Second
	if raw := config.EnvOr("EGRESS_DIAL_TIMEOUT", ""); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			defaultTimeout = d
		}
	}

	fs.StringVar(&slotsRaw, "slots", config.EnvOr("EGRESS_SLOTS", ""), "slot definitions")
	fs.StringVar(&listenHost, "listen-host", config.EnvOr("EGRESS_LISTEN_HOST", "127.0.0.1"), "proxy listen IPv4")
	fs.StringVar(&healthAddr, "health-addr", config.EnvOr("EGRESS_HEALTH_ADDR", "127.0.0.1:18090"), "health listen ipv4:port")
	fs.StringVar(&authUser, "auth-user", config.EnvOr("EGRESS_AUTH_USER", ""), "proxy auth user")
	fs.StringVar(&authPass, "auth-pass", config.EnvOr("EGRESS_AUTH_PASS", ""), "proxy auth pass")
	fs.DurationVar(&dialTimeout, "dial-timeout", defaultTimeout, "upstream dial timeout")
	fs.BoolVar(&netnsEnabled, "netns-enabled", config.ParseBoolEnv(config.EnvOr("EGRESS_NETNS_ENABLED", "false")), "enable netns management")
	fs.StringVar(&nic, "nic", config.EnvOr("EGRESS_NIC", ""), "host outbound NIC")
	fs.StringVar(&cidrBaseRaw, "netns-cidr-base", config.EnvOr("EGRESS_NETNS_CIDR_BASE", "10.200.0.0/16"), "netns veth CIDR base")
	fs.StringVar(&dnsRaw, "netns-dns", config.EnvOr("EGRESS_NETNS_DNS", "1.1.1.1,8.8.8.8"), "netns DNS servers")
	fs.StringVar(&allowCIDRRaw, "internal-allow-cidr", config.EnvOr("EGRESS_INTERNAL_ALLOW_CIDR", ""), "internal allow CIDRs")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, true, nil
		}
		return nil, false, err
	}

	effectiveNetNS := netnsEnabled || cmd == "apply-netns" || cmd == "remove-netns" || cmd == "status"
	cidrBase, err := netip.ParsePrefix(cidrBaseRaw)
	if err != nil || !cidrBase.Addr().Is4() {
		return nil, false, fmt.Errorf("invalid netns-cidr-base %q", cidrBaseRaw)
	}
	dnsList, err := config.ParseDNSList(dnsRaw)
	if err != nil {
		return nil, false, err
	}
	allowCIDRs, err := config.ParseCIDRList(allowCIDRRaw)
	if err != nil {
		return nil, false, err
	}
	slots, err := config.ParseSlots(slotsRaw, cidrBase, effectiveNetNS)
	if err != nil {
		return nil, false, err
	}

	return &config.Config{
		ListenHost:        listenHost,
		HealthAddr:        healthAddr,
		NIC:               nic,
		AuthUser:          authUser,
		AuthPass:          authPass,
		DialTimeout:       dialTimeout,
		NetNSEnabled:      netnsEnabled,
		NetNSCIDRBase:     cidrBase,
		NetNSDNS:          dnsList,
		InternalAllowCIDR: allowCIDRs,
		Slots:             slots,
	}, false, nil
}

func runServe(cfg *config.Config) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	nsMgr := netns.NewManager()
	if cfg.NetNSEnabled {
		if err := nsMgr.Apply(ctx, cfg); err != nil {
			return fmt.Errorf("reconcile netns on startup: %w", err)
		}
		log.Printf("multi-egress-gateway: reconciled netns/SNAT on %s (%d slots)", cfg.NIC, len(cfg.Slots))
	}

	var (
		servers  []*http.Server
		runtimes []health.SlotRuntime
		errCh    = make(chan error, len(cfg.Slots)+1)
		wg       sync.WaitGroup
	)

	for _, slot := range cfg.Slots {
		addr := net.JoinHostPort(cfg.ListenHost, strconv.Itoa(slot.ProxyPort))
		ln, err := net.Listen("tcp4", addr)
		if err != nil {
			shutdownAll(servers)
			return fmt.Errorf("listen slot %q on %s: %w", slot.Name, addr, err)
		}
		h := proxy.NewHandler(slot.Name, slot.BindIP, cfg.AuthUser, cfg.AuthPass, cfg.DialTimeout)
		srv := &http.Server{
			Addr:              addr,
			Handler:           h,
			ReadHeaderTimeout: 15 * time.Second,
			IdleTimeout:       90 * time.Second,
		}
		servers = append(servers, srv)
		runtimes = append(runtimes, health.SlotRuntime{Slot: slot, Handler: h})

		log.Printf("slot=%s listen=%s bind=%s netns=%s", slot.Name, addr, slot.BindIP.String(), slot.NetNS)
		wg.Add(1)
		go func(s *http.Server, l net.Listener) {
			defer wg.Done()
			if err := s.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}(srv, ln)
	}

	if cfg.HealthAddr != "" {
		ln, err := net.Listen("tcp4", cfg.HealthAddr)
		if err != nil {
			shutdownAll(servers)
			return fmt.Errorf("listen health server on %s: %w", cfg.HealthAddr, err)
		}
		hs := health.NewServer(cfg, runtimes, nsMgr)
		srv := &http.Server{
			Addr:              cfg.HealthAddr,
			Handler:           hs.Handler(),
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       30 * time.Second,
		}
		servers = append(servers, srv)
		log.Printf("health listen=http://%s/healthz status=http://%s/status", cfg.HealthAddr, cfg.HealthAddr)
		wg.Add(1)
		go func(s *http.Server, l net.Listener) {
			defer wg.Done()
			if err := s.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}(srv, ln)
	}

	var serveErr error
	select {
	case <-ctx.Done():
		log.Printf("multi-egress-gateway: shutting down...")
	case err := <-errCh:
		serveErr = err
		log.Printf("multi-egress-gateway: server error: %v", err)
	}

	shutdownAll(servers)
	for _, rt := range runtimes {
		rt.Handler.CloseIdleConnections()
	}
	wg.Wait()
	return serveErr
}

func shutdownAll(servers []*http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(ctx)
	}
}
