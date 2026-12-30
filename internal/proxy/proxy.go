package proxy

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	cgnatPrefix           = netip.MustParsePrefix("100.64.0.0/10")
	errBlockedDestination = errors.New("destination address blocked by egress policy")
)

var hopByHopHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Proxy-Connection", "TE", "Trailer", "Transfer-Encoding", "Upgrade",
}

// IsBlockedIPv4 returns true for loopback, RFC1918 private, link-local (including cloud
// metadata 169.254.169.254), CGNAT (100.64.0.0/10), multicast, unspecified, or non-IPv4.
func IsBlockedIPv4(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip4)
	if !ok {
		return true
	}
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() || cgnatPrefix.Contains(addr) {
		return true
	}
	return false
}

// Stats holds lock-free per-slot runtime telemetry.
type Stats struct {
	ActiveConns   int64 `json:"active_conns"`
	TotalRequests int64 `json:"total_requests"`
	TotalBlocked  int64 `json:"total_blocked"`
	TotalAuthFail int64 `json:"total_auth_fail"`
	TotalDialErr  int64 `json:"total_dial_err"`
}

// Handler serves authenticated HTTP forward and HTTPS CONNECT requests over a single
// outbound IPv4 source address.
type Handler struct {
	slotName         string
	bindIP           net.IP
	authUser         string
	authPass         string
	dialTimeout      time.Duration
	allowPrivateDest bool // unit tests only
	transport        *http.Transport

	activeConns   atomic.Int64
	totalRequests atomic.Int64
	totalBlocked  atomic.Int64
	totalAuthFail atomic.Int64
	totalDialErr  atomic.Int64
}

func NewHandler(slotName string, bindIP net.IP, user, pass string, dialTimeout time.Duration) *Handler {
	return newHandler(slotName, bindIP, user, pass, dialTimeout, false)
}

func newHandler(slotName string, bindIP net.IP, user, pass string, dialTimeout time.Duration, allowPrivateDest bool) *Handler {
	if dialTimeout <= 0 {
		dialTimeout = 15 * time.Second
	}
	h := &Handler{
		slotName:         slotName,
		bindIP:           bindIP.To4(),
		authUser:         user,
		authPass:         pass,
		dialTimeout:      dialTimeout,
		allowPrivateDest: allowPrivateDest,
	}
	h.transport = &http.Transport{
		DialContext:           h.dialContext,
		MaxIdleConns:          64,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return h
}

func (h *Handler) Stats() Stats {
	return Stats{
		ActiveConns:   h.activeConns.Load(),
		TotalRequests: h.totalRequests.Load(),
		TotalBlocked:  h.totalBlocked.Load(),
		TotalAuthFail: h.totalAuthFail.Load(),
		TotalDialErr:  h.totalDialErr.Load(),
	}
}

func (h *Handler) CloseIdleConnections() {
	if h.transport != nil {
		h.transport.CloseIdleConnections()
	}
}

func (h *Handler) checkAuth(r *http.Request) bool {
	hdr := strings.TrimSpace(r.Header.Get("Proxy-Authorization"))
	if len(hdr) < 6 || !strings.EqualFold(hdr[:6], "Basic ") {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(hdr[6:]))
	if err != nil {
		return false
	}
	parts := strings.SplitN(string(decoded), ":", 2)
	if len(parts) != 2 {
		return false
	}
	uOK := subtle.ConstantTimeCompare([]byte(parts[0]), []byte(h.authUser)) == 1
	pOK := subtle.ConstantTimeCompare([]byte(parts[1]), []byte(h.authPass)) == 1
	return uOK && pOK
}

func (h *Handler) dialContext(ctx context.Context, _, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid target address: %w", err)
	}
	var ips []net.IP
	if parsed := net.ParseIP(host); parsed != nil {
		if ip4 := parsed.To4(); ip4 != nil {
			ips = []net.IP{ip4}
		} else {
			return nil, errBlockedDestination
		}
	} else {
		resolved, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
		if err != nil {
			return nil, err
		}
		for _, ip := range resolved {
			if ip4 := ip.To4(); ip4 != nil {
				ips = append(ips, ip4)
			}
		}
	}
	if len(ips) == 0 {
		return nil, errors.New("no IPv4 addresses resolved")
	}
	for _, ip := range ips {
		if !h.allowPrivateDest && IsBlockedIPv4(ip) {
			return nil, errBlockedDestination
		}
	}
	d := &net.Dialer{
		LocalAddr: &net.TCPAddr{IP: h.bindIP},
		Timeout:   h.dialTimeout,
		KeepAlive: 30 * time.Second,
	}
	var lastErr error
	for _, ip := range ips {
		conn, err := d.DialContext(ctx, "tcp4", net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.totalRequests.Add(1)
	if !h.checkAuth(r) {
		h.totalAuthFail.Add(1)
		w.Header().Set("Proxy-Authenticate", `Basic realm="multi-egress"`)
		http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
		return
	}
	if r.Method == http.MethodConnect {
		h.handleConnect(w, r)
		return
	}
	h.handleHTTP(w, r)
}

func (h *Handler) handleConnect(w http.ResponseWriter, r *http.Request) {
	target := r.Host
	if _, _, err := net.SplitHostPort(target); err != nil {
		target = net.JoinHostPort(target, "443")
	}
	upConn, err := h.dialContext(r.Context(), "tcp4", target)
	if err != nil {
		if errors.Is(err, errBlockedDestination) {
			h.totalBlocked.Add(1)
			http.Error(w, "forbidden destination", http.StatusForbidden)
			return
		}
		h.totalDialErr.Add(1)
		http.Error(w, "upstream dial failed", http.StatusBadGateway)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upConn.Close()
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	clientConn, bufRW, err := hj.Hijack()
	if err != nil {
		_ = upConn.Close()
		return
	}
	if _, err := clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		_ = clientConn.Close()
		_ = upConn.Close()
		return
	}

	h.activeConns.Add(1)
	defer h.activeConns.Add(-1)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(upConn, bufRW)
		if tc, ok := upConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(clientConn, upConn)
		if tc, ok := clientConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	wg.Wait()
	_ = clientConn.Close()
	_ = upConn.Close()
}

func (h *Handler) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL == nil || (r.URL.Scheme != "http" && r.URL.Scheme != "https") || r.URL.Host == "" {
		http.Error(w, "absolute proxy URL required", http.StatusBadRequest)
		return
	}
	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	for _, hdr := range hopByHopHeaders {
		outReq.Header.Del(hdr)
	}
	h.activeConns.Add(1)
	defer h.activeConns.Add(-1)

	resp, err := h.transport.RoundTrip(outReq)
	if err != nil {
		if errors.Is(err, errBlockedDestination) {
			h.totalBlocked.Add(1)
			http.Error(w, "forbidden destination", http.StatusForbidden)
			return
		}
		h.totalDialErr.Add(1)
		http.Error(w, "upstream request failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	dst := w.Header()
	for k, vals := range resp.Header {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
	for _, hdr := range hopByHopHeaders {
		dst.Del(hdr)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
