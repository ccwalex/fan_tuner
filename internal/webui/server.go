package webui

import (
	"context"
	_ "embed"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/alexpy/fan_optimizer/internal/config"
)

//go:embed page.html
var pageHTML []byte

// Server serves GPU curve and case-fan min PWM editor on localhost.
type Server struct {
	Addr       string
	GPUPath    string
	GroupsPath string
	SocketPath string
	OnApply    func(cfg config.GPUCurveConfig)
	OnGroups   func(cfg config.GroupsConfig)
	OnTargets  func(cfg config.GroupsConfig)
}

// Run starts HTTP server until ctx done.
func (s *Server) Run(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(pageHTML)
	})
	mux.HandleFunc("/api/gpu-curve", s.handleGPUCurve)
	mux.HandleFunc("/api/groups", s.handleGroups)
	mux.HandleFunc("/api/targets", s.handleTargets)
	mux.HandleFunc("/api/status", s.handleStatus)

	srv := &http.Server{Addr: s.Addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sh, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(sh)
	}()
	return srv.ListenAndServe()
}

func (s *Server) handleGPUCurve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		var cfg config.GPUCurveConfig
		if err := config.LoadJSON(s.GPUPath, &cfg); err != nil {
			cfg = config.GPUCurveConfig{Mode: "curve", TCritC: 83, GPUs: []config.GPUParams{{
				Index: 0, TOn: 45, TOff: 42, MinDuty: 30, TFull: 75, Scale: 1, SlewUp: 8, SlewDown: 4,
			}}}
		}
		_ = json.NewEncoder(w).Encode(cfg)
	case http.MethodPost:
		var cfg config.GPUCurveConfig
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		for i := range cfg.GPUs {
			cfg.GPUs[i].CurveGen++
		}
		if err := config.SaveJSON(s.GPUPath, cfg); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		if s.OnApply != nil {
			s.OnApply(cfg)
		}
		if s.SocketPath != "" {
			_ = notifyDaemon(s.SocketPath, s.GPUPath)
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func notifyDaemon(socketPath, gpuPath string) error {
	conn, err := net.DialTimeout("unix", socketPath, 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	msg, _ := json.Marshal(map[string]string{"cmd": "reload-gpu", "path": gpuPath})
	_, err = conn.Write(msg)
	return err
}

// groupsAPI is the wire format for /api/groups.
type groupsAPI struct {
	Groups []groupMinAPI `json:"groups"`
}

type groupMinAPI struct {
	Name   string  `json:"name"`
	MinPWM float64 `json:"min_pwm"`
}

func (s *Server) handleGroups(w http.ResponseWriter, r *http.Request) {
	if s.GroupsPath == "" {
		http.Error(w, "groups path not configured", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		var cfg config.GroupsConfig
		if err := config.LoadJSON(s.GroupsPath, &cfg); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		cfg.Defaults()
		out := groupsAPI{Groups: make([]groupMinAPI, 0, len(cfg.Groups))}
		for _, g := range cfg.Groups {
			out.Groups = append(out.Groups, groupMinAPI{Name: g.Name, MinPWM: g.MinPWM})
		}
		_ = json.NewEncoder(w).Encode(out)
	case http.MethodPost:
		var body groupsAPI
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		var cfg config.GroupsConfig
		if err := config.LoadJSON(s.GroupsPath, &cfg); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		updates := make([]config.GroupPWM, len(body.Groups))
		for i, g := range body.Groups {
			updates[i] = config.GroupPWM{Name: g.Name, MinPWM: g.MinPWM}
		}
		if err := cfg.MergeGroupMinPWM(updates); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		cfg.Defaults()
		if err := config.SaveJSON(s.GroupsPath, cfg); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		if s.OnGroups != nil {
			s.OnGroups(cfg)
		}
		if s.SocketPath != "" {
			_ = notifyDaemonGroups(s.SocketPath, s.GroupsPath)
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func notifyDaemonGroups(socketPath, groupsPath string) error {
	conn, err := net.DialTimeout("unix", socketPath, 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	msg, _ := json.Marshal(map[string]string{"cmd": "reload-groups", "path": groupsPath})
	_, err = conn.Write(msg)
	return err
}

// targetsAPI is the wire format for /api/targets.
type targetsAPI struct {
	TargetsC   config.TempTargets `json:"temp_targets_c"`
	HardCapC   config.TempTargets `json:"temp_hard_cap_c"`
	UndercoolC float64            `json:"undercool_margin_c,omitempty"`
}

func (s *Server) handleTargets(w http.ResponseWriter, r *http.Request) {
	if s.GroupsPath == "" {
		http.Error(w, "groups path not configured", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		var cfg config.GroupsConfig
		if err := config.LoadJSON(s.GroupsPath, &cfg); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		cfg.Defaults()
		_ = json.NewEncoder(w).Encode(targetsAPI{
			TargetsC: cfg.TempTargetsC, HardCapC: cfg.TempHardCapC,
			UndercoolC: cfg.UndercoolMarginC,
		})
	case http.MethodPost:
		var body targetsAPI
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		var cfg config.GroupsConfig
		if err := config.LoadJSON(s.GroupsPath, &cfg); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		cfg.Defaults()
		if err := cfg.MergeTargets(body.TargetsC, body.HardCapC); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		if err := config.SaveJSON(s.GroupsPath, cfg); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		if s.OnTargets != nil {
			s.OnTargets(cfg)
		}
		if s.SocketPath != "" {
			_ = notifyDaemonGroups(s.SocketPath, s.GroupsPath)
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleStatus proxies the daemon's live status document over the socket.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if s.SocketPath == "" {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "no daemon socket configured"})
		return
	}
	conn, err := net.DialTimeout("unix", s.SocketPath, 2*time.Second)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "daemon not reachable: " + err.Error()})
		return
	}
	defer conn.Close()
	_, _ = conn.Write([]byte(`{"cmd":"status"}`))
	b, err := io.ReadAll(conn)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	_, _ = w.Write(b)
}