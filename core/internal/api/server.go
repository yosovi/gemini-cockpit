package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"gemini-cockpit/internal/account"
	"gemini-cockpit/internal/config"
	"gemini-cockpit/internal/gemini"
	"gemini-cockpit/internal/mcpserver"
	"gemini-cockpit/internal/netproxy"
)

type Server struct {
	store      *config.Store
	accounts   *account.Manager
	proxy      *netproxy.Engine
	mcp        *mcpserver.Server
	onShutdown func()

	sseMu      sync.Mutex
	sseClients map[chan []byte]struct{}

	lanMu     sync.Mutex
	lanServer *http.Server
	lanAddr   string
}

func NewServer(store *config.Store, accounts *account.Manager, proxy *netproxy.Engine) *Server {
	s := &Server{
		store:      store,
		accounts:   accounts,
		proxy:      proxy,
		sseClients: make(map[chan []byte]struct{}),
	}
	s.mcp = mcpserver.NewServer(s.handleMCPTool)
	return s
}

func (s *Server) SetShutdownFunc(fn func()) {
	s.onShutdown = fn
}

func (s *Server) MCPServer() *mcpserver.Server {
	return s.mcp
}

func (s *Server) Broadcast(event string, payload any) {
	msg := map[string]any{"event": event, "data": payload}
	b, err := json.Marshal(msg)
	if err != nil {
		return
	}
	frame := []byte("data: " + string(b) + "\n\n")
	s.sseMu.Lock()
	for ch := range s.sseClients {
		select {
		case ch <- frame:
		default:
		}
	}
	s.sseMu.Unlock()
}

func (s *Server) LocalHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.Handle("/mcp", s.requireLocalAuth(s.mcp))
	mux.HandleFunc("/api/events", s.handleSSE)
	mux.HandleFunc("/api/status", s.authLocal(s.handleStatus))
	mux.HandleFunc("/api/accounts", s.authLocal(s.handleAccounts))
	mux.HandleFunc("/api/accounts/import-current", s.authLocal(s.handleImportCurrent))
	mux.HandleFunc("/api/accounts/login/start", s.authLocal(s.handleLoginStart))
	mux.HandleFunc("/api/accounts/login/complete", s.authLocal(s.handleLoginComplete))
	mux.HandleFunc("/api/accounts/login/cancel", s.authLocal(s.handleLoginCancel))
	mux.HandleFunc("/api/accounts/import-zip", s.authLocal(s.handleImportZip))
	mux.HandleFunc("/api/accounts/save-active", s.authLocal(s.handleSaveActive))
	mux.HandleFunc("/api/accounts/", s.authLocal(s.handleAccountByID))
	mux.HandleFunc("/api/gemini/", s.authLocal(s.handleGeminiControl))
	mux.HandleFunc("/api/proxy/start", s.authLocal(s.handleProxyStart))
	mux.HandleFunc("/api/proxy/stop", s.authLocal(s.handleProxyStop))
	mux.HandleFunc("/api/proxy/test", s.authLocal(s.handleProxyTest))
	mux.HandleFunc("/api/proxy/logs", s.authLocal(s.handleProxyLogs))
	mux.HandleFunc("/api/proxy/logs/clear", s.authLocal(s.handleProxyLogsClear))
	mux.HandleFunc("/api/config", s.authLocal(s.handleConfig))
	mux.HandleFunc("/api/lan/restart", s.authLocal(s.handleLANRestart))
	mux.HandleFunc("/api/lan/ips", s.authLocal(s.handleLANIPs))
	mux.HandleFunc("/api/shutdown", s.authLocal(s.handleShutdown))
	return corsLocal(mux)
}

func (s *Server) LANHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(lanControlHTML))
	})
	mux.Handle("/mcp", s.requireLANAuth(s.mcp))
	mux.HandleFunc("/api/status", s.authLAN(s.handleStatus))
	mux.HandleFunc("/api/accounts", s.authLAN(s.handleAccountsReadOnly))
	mux.HandleFunc("/api/accounts/", s.authLAN(s.handleAccountSwitchLAN))
	mux.HandleFunc("/api/gemini/", s.authLAN(s.handleGeminiControl))
	mux.HandleFunc("/api/proxy/start", s.authLAN(s.handleProxyStart))
	mux.HandleFunc("/api/proxy/stop", s.authLAN(s.handleProxyStop))
	mux.HandleFunc("/api/proxy/test", s.authLAN(s.handleProxyTest))
	return mux
}

func (s *Server) SyncLANListener() error {
	cfg := s.store.Get()
	s.lanMu.Lock()
	defer s.lanMu.Unlock()

	desired := ""
	if cfg.LAN.Enabled {
		desired = fmt.Sprintf("0.0.0.0:%d", cfg.LAN.Port)
	}
	if s.lanServer != nil && s.lanAddr == desired {
		return nil
	}
	if s.lanServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = s.lanServer.Shutdown(ctx)
		cancel()
		s.lanServer = nil
		s.lanAddr = ""
	}
	if !cfg.LAN.Enabled {
		s.Broadcast("lan_status", map[string]any{"enabled": false})
		return nil
	}
	srv := &http.Server{
		Addr:    desired,
		Handler: s.LANHandler(),
	}
	ln, err := net.Listen("tcp", desired)
	if err != nil {
		return fmt.Errorf("listen LAN %s: %w", desired, err)
	}
	s.lanServer = srv
	s.lanAddr = desired
	go func() {
		_ = srv.Serve(ln)
	}()
	s.Broadcast("lan_status", map[string]any{"enabled": true, "port": cfg.LAN.Port, "ips": listLANIPs()})
	return nil
}

func (s *Server) StopLAN() {
	s.lanMu.Lock()
	defer s.lanMu.Unlock()
	if s.lanServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = s.lanServer.Shutdown(ctx)
		cancel()
		s.lanServer = nil
		s.lanAddr = ""
	}
}

func (s *Server) checkLocalToken(r *http.Request) bool {
	tok := s.store.Get().APIToken
	if tok == "" {
		return false
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		got := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		return subtle.ConstantTimeCompare([]byte(got), []byte(tok)) == 1
	}
	if q := r.URL.Query().Get("token"); q != "" {
		return subtle.ConstantTimeCompare([]byte(q), []byte(tok)) == 1
	}
	return false
}

func (s *Server) checkLANAuth(r *http.Request) bool {
	cfg := s.store.Get()
	if cfg.APIToken != "" {
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			got := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
			if subtle.ConstantTimeCompare([]byte(got), []byte(cfg.APIToken)) == 1 {
				return true
			}
		}
	}
	if cfg.LAN.PIN != "" {
		if pin := strings.TrimSpace(r.Header.Get("X-Cockpit-Pin")); pin != "" {
			if subtle.ConstantTimeCompare([]byte(pin), []byte(cfg.LAN.PIN)) == 1 {
				return true
			}
		}
	}
	return false
}

func (s *Server) authLocal(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.checkLocalToken(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func (s *Server) requireLocalAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.checkLocalToken(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) authLAN(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.checkLANAuth(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized: provide Bearer token or X-Cockpit-Pin"})
			return
		}
		next(w, r)
	}
}

func (s *Server) requireLANAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.checkLANAuth(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func corsLocal(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Cockpit-Pin")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	if !s.checkLocalToken(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	ch := make(chan []byte, 64)
	s.sseMu.Lock()
	s.sseClients[ch] = struct{}{}
	s.sseMu.Unlock()
	defer func() {
		s.sseMu.Lock()
		delete(s.sseClients, ch)
		s.sseMu.Unlock()
	}()
	_, _ = w.Write([]byte(": connected\n\n"))
	flusher.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-ch:
			_, _ = w.Write(msg)
			flusher.Flush()
		}
	}
}

func (s *Server) statusSnapshot() map[string]any {
	cfg := s.store.Get()
	install := gemini.DetectInstall(cfg.GeminiExePath)
	procs, _ := gemini.ListTargetProcesses(cfg.TargetProcesses)
	live := gemini.ReadActiveMeta(cfg.GeminiRoamingDir)
	return map[string]any{
		"install":           install,
		"gemini_processes":  procs,
		"live_account":      live,
		"active_account_id": cfg.ActiveAccountID,
		"proxy":             s.proxy.Status(),
		"login_state":       s.accounts.GetLoginState(),
		"lan": map[string]any{
			"enabled": cfg.LAN.Enabled,
			"port":    cfg.LAN.Port,
			"ips":     listLANIPs(),
		},
		"api_port": cfg.APIPort,
	}
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.statusSnapshot())
}

func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	list, err := s.accounts.List()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": list})
}

func (s *Server) handleAccountsReadOnly(w http.ResponseWriter, r *http.Request) {
	s.handleAccounts(w, r)
}

func (s *Server) handleImportCurrent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	var body struct {
		Label string `json:"label"`
		Color string `json:"color"`
		Note  string `json:"note"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	meta, err := s.accounts.ImportCurrent(body.Label, body.Color, body.Note)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) handleLoginStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	var body struct {
		Label         string              `json:"label"`
		Color         string              `json:"color"`
		Note          string              `json:"note"`
		ExistingID    string              `json:"existing_id"`
		ProxyOverride *config.ProxyConfig `json:"proxy_override"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	meta, err := s.accounts.BeginLoginFlow(r.Context(), body.Label, body.Color, body.Note, body.ProxyOverride, body.ExistingID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "account": meta})
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) handleLoginComplete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	meta, err := s.accounts.CompleteLoginFlow()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) handleLoginCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	s.accounts.CancelLoginFlow()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSaveActive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	meta, err := s.accounts.SaveActiveSnapshot()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) handleImportZip(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	var body struct {
		Path  string `json:"path"`
		Label string `json:"label"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	meta, err := s.accounts.ImportArchive(body.Path, body.Label)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) handleAccountByID(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/accounts/")
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing account id"})
		return
	}
	id := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	switch {
	case action == "switch" && r.Method == http.MethodPost:
		var body struct {
			Restart *bool `json:"restart"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		restart := true
		if body.Restart != nil {
			restart = *body.Restart
		}
		meta, err := s.accounts.Switch(r.Context(), id, restart)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, meta)
	case action == "export" && r.Method == http.MethodPost:
		var body struct {
			Path string `json:"path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Path) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "path is required"})
			return
		}
		if err := s.accounts.ExportArchive(id, body.Path); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": body.Path})
	case action == "" && (r.Method == http.MethodPatch || r.Method == http.MethodPut):
		var body struct {
			Label              *string             `json:"label"`
			Color              *string             `json:"color"`
			Note               *string             `json:"note"`
			ProxyOverride      *config.ProxyConfig `json:"proxy_override"`
			ClearProxyOverride bool                `json:"clear_proxy_override"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		meta, err := s.accounts.UpdateMeta(id, body.Label, body.Color, body.Note, body.ProxyOverride, body.ClearProxyOverride)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, meta)
	case action == "" && r.Method == http.MethodDelete:
		force := r.URL.Query().Get("force") == "true"
		if err := s.accounts.Delete(id, force); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown account route"})
	}
}

func (s *Server) handleAccountSwitchLAN(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/accounts/")
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) != 2 || parts[1] != "switch" || r.Method != http.MethodPost {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "LAN mode only exposes account switch"})
		return
	}
	var body struct {
		Restart *bool `json:"restart"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	restart := true
	if body.Restart != nil {
		restart = *body.Restart
	}
	meta, err := s.accounts.Switch(r.Context(), parts[0], restart)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) handleGeminiControl(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	action := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/gemini/"), "/")
	res, err := s.controlGemini(r.Context(), action)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) controlGemini(ctx context.Context, action string) (map[string]any, error) {
	cfg := s.store.Get()
	proxy := s.accounts.EffectiveProxy(cfg.ActiveAccountID)
	proxyURL := ""
	if proxy.Enabled {
		proxyURL = proxy.URL()
	}
	switch action {
	case "start":
		if err := gemini.Start(cfg.GeminiExePath, proxyURL); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "action": "start"}, nil
	case "stop":
		if err := gemini.StopGraceful(ctx, cfg.TargetProcesses, cfg.GeminiRoamingDir, 8*time.Second); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "action": "stop"}, nil
	case "restart":
		_ = gemini.StopGraceful(ctx, cfg.TargetProcesses, cfg.GeminiRoamingDir, 8*time.Second)
		if err := gemini.Start(cfg.GeminiExePath, proxyURL); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "action": "restart"}, nil
	default:
		return nil, fmt.Errorf("unknown gemini action: %s", action)
	}
}

func (s *Server) handleProxyStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	if err := s.proxy.Start(); err != nil {
		code := http.StatusBadRequest
		if err == netproxy.ErrAdminRequired {
			code = http.StatusForbidden
		}
		writeJSON(w, code, map[string]any{"error": err.Error(), "status": s.proxy.Status()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": s.proxy.Status()})
}

func (s *Server) handleProxyStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	_ = s.proxy.Stop()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": s.proxy.Status()})
}

func (s *Server) handleProxyTest(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Proxy   *config.ProxyConfig `json:"proxy"`
		Targets []string            `json:"targets"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	p := s.proxy.GetUpstream()
	if body.Proxy != nil {
		p = *body.Proxy
	}
	if err := p.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	res := netproxy.TestProxy(r.Context(), p, body.Targets)
	writeJSON(w, http.StatusOK, map[string]any{"proxy": p.SafeURL(), "results": res})
}

func (s *Server) handleProxyLogs(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"logs": s.proxy.Logs()})
}

func (s *Server) handleProxyLogsClear(w http.ResponseWriter, r *http.Request) {
	s.proxy.ClearLogs()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.store.Get())
	case http.MethodPut, http.MethodPatch:
		var patch struct {
			GeminiExePath               *string             `json:"gemini_exe_path"`
			DefaultProxy                *config.ProxyConfig `json:"default_proxy"`
			ProxyAutoStart              *bool               `json:"proxy_auto_start"`
			PreservePreferencesOnSwitch *bool               `json:"preserve_preferences_on_switch"`
			TargetProcesses             []string            `json:"target_processes"`
			LAN                         *config.LANConfig   `json:"lan"`
			RegenerateToken             bool                `json:"regenerate_token"`
			RegeneratePIN               bool                `json:"regenerate_pin"`
		}
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		updated, err := s.store.Update(func(c *config.Config) error {
			if patch.GeminiExePath != nil {
				c.GeminiExePath = strings.TrimSpace(*patch.GeminiExePath)
			}
			if patch.DefaultProxy != nil {
				if err := patch.DefaultProxy.Validate(); err != nil {
					return err
				}
				c.DefaultProxy = *patch.DefaultProxy
			}
			if patch.ProxyAutoStart != nil {
				c.ProxyAutoStart = *patch.ProxyAutoStart
			}
			if patch.PreservePreferencesOnSwitch != nil {
				c.PreservePreferencesOnSwitch = *patch.PreservePreferencesOnSwitch
			}
			if len(patch.TargetProcesses) > 0 {
				c.TargetProcesses = patch.TargetProcesses
			}
			if patch.LAN != nil {
				if patch.LAN.Port < 1 || patch.LAN.Port > 65535 {
					return fmt.Errorf("invalid LAN port %d", patch.LAN.Port)
				}
				c.LAN = *patch.LAN
				if c.LAN.Enabled && strings.TrimSpace(c.LAN.PIN) == "" {
					c.LAN.PIN = config.GeneratePIN(6)
				}
			}
			if patch.RegenerateToken {
				c.APIToken = config.GenerateToken(32)
			}
			if patch.RegeneratePIN {
				c.LAN.PIN = config.GeneratePIN(6)
			}
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		s.proxy.SetUpstream(s.accounts.EffectiveProxy(updated.ActiveAccountID))
		if err := config.WriteRuntime(config.RuntimeInfo{
			PID:     os.Getpid(),
			APIPort: updated.APIPort,
			Token:   updated.APIToken,
			DataDir: config.DataDir(),
			IsAdmin: netproxy.IsAdmin(),
		}); err != nil {
			_ = err
		}
		if err := s.SyncLANListener(); err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"config": updated, "lan_error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"config": updated})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
	}
}

func (s *Server) handleLANRestart(w http.ResponseWriter, r *http.Request) {
	if err := s.SyncLANListener(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ips": listLANIPs()})
}

func (s *Server) handleLANIPs(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ips": listLANIPs()})
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	if s.onShutdown != nil {
		go func() {
			time.Sleep(100 * time.Millisecond)
			s.onShutdown()
		}()
	}
}

func (s *Server) handleMCPTool(ctx context.Context, name string, args map[string]any) (any, error) {
	switch name {
	case "cockpit_status":
		return s.statusSnapshot(), nil
	case "list_accounts":
		list, err := s.accounts.List()
		if err != nil {
			return nil, err
		}
		return map[string]any{"accounts": list}, nil
	case "switch_account":
		q, _ := args["account"].(string)
		if strings.TrimSpace(q) == "" {
			return nil, fmt.Errorf("account argument is required")
		}
		id, err := s.accounts.ResolveID(q)
		if err != nil {
			return nil, err
		}
		restart := true
		if b, ok := args["restart"].(bool); ok {
			restart = b
		}
		return s.accounts.Switch(ctx, id, restart)
	case "control_gemini":
		action, _ := args["action"].(string)
		return s.controlGemini(ctx, action)
	case "proxy_control":
		action, _ := args["action"].(string)
		switch action {
		case "status":
			return s.proxy.Status(), nil
		case "start":
			if err := s.proxy.Start(); err != nil {
				return nil, err
			}
			return s.proxy.Status(), nil
		case "stop":
			_ = s.proxy.Stop()
			return s.proxy.Status(), nil
		case "test":
			p := s.proxy.GetUpstream()
			return map[string]any{"proxy": p.SafeURL(), "results": netproxy.TestProxy(ctx, p, nil)}, nil
		case "set_upstream":
			p := s.store.Get().DefaultProxy
			if v, ok := args["scheme"].(string); ok && v != "" {
				p.Scheme = v
			}
			if v, ok := args["host"].(string); ok && v != "" {
				p.Host = v
			}
			if v, ok := args["port"].(float64); ok && v > 0 {
				p.Port = int(v)
			}
			p.Enabled = true
			if err := p.Validate(); err != nil {
				return nil, err
			}
			_, err := s.store.Update(func(c *config.Config) error {
				c.DefaultProxy = p
				return nil
			})
			if err != nil {
				return nil, err
			}
			s.proxy.SetUpstream(p)
			return s.proxy.Status(), nil
		default:
			return nil, fmt.Errorf("unknown proxy_control action: %s", action)
		}
	default:
		return nil, fmt.Errorf("unknown tool: %s", name)
	}
}

func listLANIPs() []string {
	var ips []string
	ifaces, err := net.Interfaces()
	if err != nil {
		return ips
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP != nil {
				if ip4 := ipnet.IP.To4(); ip4 != nil && !ip4.IsLoopback() && !ip4.IsLinkLocalUnicast() {
					ips = append(ips, ip4.String())
				}
			}
		}
	}
	return ips
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
