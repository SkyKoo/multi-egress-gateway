package health

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/SkyKoo/multi-egress-gateway/internal/config"
	"github.com/SkyKoo/multi-egress-gateway/internal/netns"
	"github.com/SkyKoo/multi-egress-gateway/internal/proxy"
)

type SlotRuntime struct {
	Slot    config.Slot
	Handler *proxy.Handler
}

type StatusInspector interface {
	Status(ctx context.Context, cfg *config.Config) []netns.SlotStatus
}

type Server struct {
	cfg       *config.Config
	slots     []SlotRuntime
	inspector StatusInspector
	startedAt time.Time
}

func NewServer(cfg *config.Config, slots []SlotRuntime, inspector StatusInspector) *Server {
	return &Server{
		cfg:       cfg,
		slots:     slots,
		inspector: inspector,
		startedAt: time.Now(),
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/status", s.handleStatus)
	return mux
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "ok",
		"slots":         len(s.slots),
		"netns_enabled": s.cfg.NetNSEnabled,
	})
}

type slotView struct {
	Name       string      `json:"name"`
	ProxyPort  int         `json:"proxy_port"`
	BindIP     string      `json:"bind_ip"`
	NetNS      string      `json:"netns,omitempty"`
	HostVeth   string      `json:"host_veth,omitempty"`
	HostIP     string      `json:"host_ip,omitempty"`
	PeerIP     string      `json:"peer_ip,omitempty"`
	NetNSReady *bool       `json:"netns_ready,omitempty"`
	Stats      proxy.Stats `json:"stats"`
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	nsReadyBySlot := map[string]bool{}
	if s.inspector != nil && s.cfg.HasNetNSSlots() {
		for _, st := range s.inspector.Status(r.Context(), s.cfg) {
			nsReadyBySlot[st.Name] = st.Ready
		}
	}

	views := make([]slotView, 0, len(s.slots))
	for _, rt := range s.slots {
		v := slotView{
			Name:      rt.Slot.Name,
			ProxyPort: rt.Slot.ProxyPort,
			BindIP:    rt.Slot.BindIP.String(),
			NetNS:     rt.Slot.NetNS,
			HostVeth:  rt.Slot.HostVeth,
			Stats:     rt.Handler.Stats(),
		}
		if rt.Slot.HostIP.IsValid() {
			v.HostIP = rt.Slot.HostIP.String()
		}
		if rt.Slot.PeerIP.IsValid() {
			v.PeerIP = rt.Slot.PeerIP.String()
		}
		if rt.Slot.NetNS != "" && s.cfg.NetNSEnabled {
			ready := nsReadyBySlot[rt.Slot.Name]
			v.NetNSReady = &ready
		}
		views = append(views, v)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "ok",
		"uptime_seconds": int64(time.Since(s.startedAt).Seconds()),
		"listen_host":    s.cfg.ListenHost,
		"netns_enabled":  s.cfg.NetNSEnabled,
		"slots":          views,
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
