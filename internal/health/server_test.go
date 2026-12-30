package health

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/SkyKoo/multi-egress-gateway/internal/config"
	"github.com/SkyKoo/multi-egress-gateway/internal/netns"
	"github.com/SkyKoo/multi-egress-gateway/internal/proxy"
)

type stubInspector struct {
	items []netns.SlotStatus
}

func (s stubInspector) Status(_ context.Context, _ *config.Config) []netns.SlotStatus {
	return s.items
}

func TestHealthAndStatusRedactsCredentials(t *testing.T) {
	base := netip.MustParsePrefix("10.200.0.0/16")
	slots, err := config.ParseSlots("slot-1:18101:198.51.100.11:egress-1", base, true)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		ListenHost:   "127.0.0.1",
		HealthAddr:   "127.0.0.1:18090",
		AuthUser:     "super-secret-user",
		AuthPass:     "super-secret-pass",
		DialTimeout:  10 * time.Second,
		NetNSEnabled: true,
		Slots:        slots,
	}
	h := proxy.NewHandler(slots[0].Name, slots[0].BindIP, cfg.AuthUser, cfg.AuthPass, cfg.DialTimeout)
	srv := NewServer(cfg, []SlotRuntime{{Slot: slots[0], Handler: h}}, stubInspector{
		items: []netns.SlotStatus{{Name: "slot-1", NetNS: "egress-1", Ready: true}},
	})

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz status=%d", rec.Code)
	}

	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/status code=%d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "super-secret-user") || strings.Contains(body, "super-secret-pass") {
		t.Fatalf("credentials leaked in /status: %s", body)
	}
	var parsed struct {
		Status string     `json:"status"`
		Slots  []slotView `json:"slots"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode /status: %v", err)
	}
	if parsed.Status != "ok" || len(parsed.Slots) != 1 || parsed.Slots[0].NetNSReady == nil || !*parsed.Slots[0].NetNSReady {
		t.Fatalf("unexpected /status payload: %+v", parsed)
	}
}
