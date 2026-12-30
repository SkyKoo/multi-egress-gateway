package proxy

import (
	"bufio"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestIsBlockedIPv4(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.1.1",
		"169.254.169.254", "100.64.0.1", "0.0.0.0", "224.0.0.1", "::1",
	}
	for _, s := range blocked {
		if !IsBlockedIPv4(net.ParseIP(s)) {
			t.Fatalf("expected %s to be blocked", s)
		}
	}
	allowed := []string{"1.1.1.1", "8.8.8.8", "198.51.100.10", "203.0.113.5"}
	for _, s := range allowed {
		if IsBlockedIPv4(net.ParseIP(s)) {
			t.Fatalf("expected %s to be allowed", s)
		}
	}
}

func TestAuthAndSSRFPolicy(t *testing.T) {
	h := NewHandler("slot-1", net.ParseIP("127.0.0.1"), "u1", "secret", 5*time.Second)
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Unauthenticated request -> 407
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("expected 407, got %d", resp.StatusCode)
	}

	// Authenticated CONNECT to cloud metadata IP -> 403
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	auth := base64.StdEncoding.EncodeToString([]byte("u1:secret"))
	_, _ = io.WriteString(conn, "CONNECT 169.254.169.254:80 HTTP/1.1\r\nHost: 169.254.169.254:80\r\nProxy-Authorization: Basic "+auth+"\r\n\r\n")
	br := bufio.NewReader(conn)
	r, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for metadata IP, got %d", r.StatusCode)
	}

	st := h.Stats()
	if st.TotalRequests != 2 || st.TotalAuthFail != 1 || st.TotalBlocked != 1 {
		t.Fatalf("unexpected stats: %+v", st)
	}
}

func TestHTTPForwardAndConnectTunnel(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			http.Error(w, "proxy auth leaked upstream", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("echo:" + r.URL.Path))
	}))
	defer upstream.Close()

	h := newHandler("slot-1", net.ParseIP("127.0.0.1"), "u1", "secret", 5*time.Second, true)
	proxySrv := httptest.NewServer(h)
	defer proxySrv.Close()

	proxyURL, _ := url.Parse(proxySrv.URL)
	proxyURL.User = url.UserPassword("u1", "secret")
	cli := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

	resp, err := cli.Get(upstream.URL + "/http-ok")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "echo:/http-ok" {
		t.Fatalf("unexpected HTTP forward result: %d %q", resp.StatusCode, string(body))
	}

	upHost := strings.TrimPrefix(upstream.URL, "http://")
	conn, err := net.Dial("tcp", strings.TrimPrefix(proxySrv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	auth := base64.StdEncoding.EncodeToString([]byte("u1:secret"))
	_, _ = io.WriteString(conn, "CONNECT "+upHost+" HTTP/1.1\r\nHost: "+upHost+"\r\nProxy-Authorization: Basic "+auth+"\r\n\r\n")
	br := bufio.NewReader(conn)
	cr, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if cr.StatusCode != 200 {
		t.Fatalf("CONNECT failed: %d", cr.StatusCode)
	}
	_, _ = io.WriteString(conn, "GET /tunnel-ok HTTP/1.1\r\nHost: "+upHost+"\r\nConnection: close\r\n\r\n")
	tr, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	tb, _ := io.ReadAll(tr.Body)
	tr.Body.Close()
	if tr.StatusCode != 200 || string(tb) != "echo:/tunnel-ok" {
		t.Fatalf("unexpected tunnel result: %d %q", tr.StatusCode, string(tb))
	}
}
