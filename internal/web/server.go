package web

import (
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NOVA-X-PANEL/NORA-TUNNEL/internal/backhaul"
	"github.com/NOVA-X-PANEL/NORA-TUNNEL/internal/config"
	"github.com/NOVA-X-PANEL/NORA-TUNNEL/internal/shadow"
	"github.com/NOVA-X-PANEL/NORA-TUNNEL/internal/system"
	"github.com/NOVA-X-PANEL/NORA-TUNNEL/internal/traffic"
	"github.com/NOVA-X-PANEL/NORA-TUNNEL/internal/tunnel"
	"github.com/NOVA-X-PANEL/NORA-TUNNEL/internal/watchdog"
)

//go:embed all:assets
var webFS embed.FS

type Server struct {
	cfgMgr    *config.Manager
	bhMgr     *backhaul.Manager
	shadowMgr *shadow.Manager
	watchdog  *watchdog.Watchdog
	mux       *http.ServeMux
	version   string

	pingMu       sync.Mutex
	lastPingAt   time.Time
	pingInFlight bool

	geoMu       sync.Mutex
	geoCache    map[string]peerCountry
	geoInFlight map[string]bool
}

type peerCountry struct {
	IP     string `json:"ip"`
	Code   string `json:"code"`
	NameFa string `json:"name_fa"`
	Flag   string `json:"flag"`
}

type ApiResponse struct {
	Success bool        `json:"success"`
	Msg     string      `json:"msg,omitempty"`
	Obj     interface{} `json:"obj,omitempty"`
}

func NewServer(cfgMgr *config.Manager, bhMgr *backhaul.Manager, shadowMgr *shadow.Manager, version string) *Server {
	wd := watchdog.NewWatchdog(cfgMgr, bhMgr, shadowMgr)
	s := &Server{
		cfgMgr:    cfgMgr,
		bhMgr:     bhMgr,
		shadowMgr: shadowMgr,
		watchdog:  wd,
		mux:       http.NewServeMux(),
		version:   version,
	}
	s.registerRoutes()
	wd.Start()
	return s
}

func (s *Server) registerRoutes() {
	// Public installation endpoints
	s.mux.HandleFunc("/install.sh", s.handleInstallScript)
	s.mux.HandleFunc("/download/", s.handleDownload)

	// API routes
	s.mux.HandleFunc("/api/auth/login", s.handleLogin)
	s.mux.HandleFunc("/api/auth/logout", s.handleLogout)
	s.mux.HandleFunc("/api/auth/check", s.handleAuthCheck)
	s.mux.HandleFunc("/api/status", s.handleStatus)
	s.mux.HandleFunc("/api/tunnel/create", s.handleCreateTunnel)
	s.mux.HandleFunc("/api/tunnel/connect", s.handleConnectTunnel)
	s.mux.HandleFunc("/api/tunnel/restart", s.handleRestartTunnel)
	s.mux.HandleFunc("/api/tunnel/stop", s.handleStopTunnel)
	s.mux.HandleFunc("/api/tunnel/remove", s.handleRemoveTunnel)
	s.mux.HandleFunc("/api/tunnel/reset", s.handleRemoveTunnel)
	s.mux.HandleFunc("/api/ports/add", s.handleAddPort)
	s.mux.HandleFunc("/api/ports/delete", s.handleDeletePort)
	s.mux.HandleFunc("/api/tunnel/switch-core", s.handleSwitchCore)
	s.mux.HandleFunc("/api/ping", s.handlePing)
	s.mux.HandleFunc("/api/logs", s.handleLogs)
	s.mux.HandleFunc("/api/settings/password", s.handleUpdatePassword)
	s.mux.HandleFunc("/api/system/version", s.handleSystemVersion)
	s.mux.HandleFunc("/api/system/update", s.handleSystemUpdate)
	s.mux.HandleFunc("/api/system/diag", s.handleSystemDiag)
	s.mux.HandleFunc("/api/traffic/reset", s.handleResetTraffic)
	s.mux.HandleFunc("/api/watchdog/status", s.handleWatchdogStatus)
	s.mux.HandleFunc("/api/watchdog/toggle", s.handleWatchdogToggle)
	s.mux.HandleFunc("/api/watchdog/restart", s.handleWatchdogRestart)
	s.mux.HandleFunc("/api/watchdog/telegram", s.handleWatchdogTelegram)
	s.mux.HandleFunc("/api/watchdog/telegram/test", s.handleWatchdogTelegramTest)

	// Static web files
	subFS, err := fs.Sub(webFS, "assets")
	if err == nil {
		fileServer := http.FileServer(http.FS(subFS))
		s.mux.Handle("/", fileServer)
	}
}

func (s *Server) handleInstallScript(w http.ResponseWriter, r *http.Request) {
	data, err := fs.ReadFile(webFS, "assets/install.sh")
	if err != nil {
		http.Error(w, "install.sh not found", http.StatusNotFound)
		return
	}

	host := r.Host
	if host == "" {
		host = "91.107.165.105:7777"
	}

	content := strings.Replace(string(data), `NORA_MIRROR=""`, fmt.Sprintf(`NORA_MIRROR="%s"`, host), 1)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(content))
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	filename := filepath.Base(r.URL.Path)
	switch filename {
	case "nora-tunnel-linux-amd64", "nora-tunnel":
		exePath, err := os.Executable()
		if err == nil {
			http.ServeFile(w, r, exePath)
			return
		}
		http.ServeFile(w, r, "/usr/local/bin/nora-tunnel")
	case "backhaul", "backhaul-linux-amd64":
		candidates := []string{"/usr/local/bin/backhaul", "/opt/nora-tunnel/bin/backhaul", "./backhaul"}
		for _, c := range candidates {
			if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
				http.ServeFile(w, r, c)
				return
			}
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) generateSessionToken() string {
	appCfg := s.cfgMgr.GetAppConfig()
	data := fmt.Sprintf("%s:%s:%s", appCfg.Username, appCfg.Password, appCfg.SecretKey)
	hash := sha256.Sum256([]byte(data))
	return hex.EncodeToString(hash[:])
}

func (s *Server) isAuthenticated(r *http.Request) bool {
	expectedToken := s.generateSessionToken()

	// 1. Check Cookie
	if c, err := r.Cookie("nora_session"); err == nil && c.Value == expectedToken {
		return true
	}

	// 2. Check Authorization Header
	authHeader := r.Header.Get("Authorization")
	if strings.HasPrefix(authHeader, "Bearer ") {
		token := strings.TrimPrefix(authHeader, "Bearer ")
		if token == expectedToken {
			return true
		}
	} else if strings.HasPrefix(authHeader, "Basic ") {
		raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(authHeader, "Basic "))
		if err == nil {
			parts := strings.SplitN(string(raw), ":", 2)
			appCfg := s.cfgMgr.GetAppConfig()
			if len(parts) == 2 && parts[0] == appCfg.Username && parts[1] == appCfg.Password {
				return true
			}
		}
	}

	return false
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.jsonResponse(w, false, "Invalid JSON", nil)
		return
	}

	appCfg := s.cfgMgr.GetAppConfig()
	if req.Username != appCfg.Username || req.Password != appCfg.Password {
		s.jsonResponse(w, false, "نام کاربری یا رمز عبور اشتباه است", nil)
		return
	}

	token := s.generateSessionToken()
	http.SetCookie(w, &http.Cookie{
		Name:     "nora_session",
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		MaxAge:   86400 * 30, // 30 days
		SameSite: http.SameSiteLaxMode,
	})

	s.jsonResponse(w, true, "ورود موفقیت‌آمیز بود", map[string]string{
		"token": token,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     "nora_session",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
	})
	s.jsonResponse(w, true, "خروج انجام شد", nil)
}

func (s *Server) handleAuthCheck(w http.ResponseWriter, r *http.Request) {
	s.jsonResponse(w, s.isAuthenticated(r), "", nil)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Enable CORS for development/cross-access
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	// Protect all /api/ endpoints except /api/auth/login and /api/auth/check
	if strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/auth/login" && r.URL.Path != "/api/auth/check" {
		if !s.isAuthenticated(r) {
			w.WriteHeader(http.StatusUnauthorized)
			s.jsonResponse(w, false, "Unauthorized", nil)
			return
		}
	}

	s.mux.ServeHTTP(w, r)
}

func (s *Server) jsonResponse(w http.ResponseWriter, success bool, msg string, obj interface{}) {
	w.Header().Set("Content-Type", "application/json")
	resp := ApiResponse{
		Success: success,
		Msg:     msg,
		Obj:     obj,
	}
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	cfg := s.cfgMgr.Get()
	if cfg.Core != "shadow" {
		s.maybeMeasurePing(cfg)
	}
	var status interface{}
	if cfg.Core == "shadow" {
		status = s.shadowMgr.GetStatus()
	} else {
		status = s.bhMgr.GetStatus()
	}

	data := map[string]interface{}{
		"peer_country": s.kharejCountry(cfg),
		"version":  s.version,
		"config":   cfg,
		"status":   status,
		"traffic":  traffic.GetCollector().GetStats(),
		"watchdog": s.watchdog.GetStatus(),
	}
	s.jsonResponse(w, true, "", data)
}

func (s *Server) handleCreateTunnel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Core        string   `json:"core"`
		IranIP      string   `json:"iran_ip"`
		Mode        string   `json:"mode"`
		Transport   string   `json:"transport"`
		ControlPort int      `json:"control_port"`
		Ports       []string `json:"ports"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.jsonResponse(w, false, "Invalid JSON: "+err.Error(), nil)
		return
	}

	if req.IranIP == "" {
		s.jsonResponse(w, false, "Iran IP is required", nil)
		return
	}

	if req.Core == "" {
		req.Core = "backhaul"
	}
	if req.Core != "backhaul" && req.Core != "shadow" {
		s.jsonResponse(w, false, "Invalid core. Must be 'backhaul' or 'shadow'", nil)
		return
	}
	if req.Mode == "" {
		req.Mode = "reverse"
	}
	if req.Mode != "reverse" && req.Mode != "direct" {
		s.jsonResponse(w, false, "Invalid mode. Must be 'reverse' or 'direct'", nil)
		return
	}
	if req.Core == "shadow" {
		req.Mode = "direct"
	}
	if req.Transport == "" {
		req.Transport = "udp+tcp"
	}
	if req.ControlPort <= 0 {
		req.ControlPort = config.DefaultControlPort
	}
	if req.ControlPort > 65535 {
		s.jsonResponse(w, false, "Control port must be between 1 and 65535", nil)
		return
	}
	if req.ControlPort == s.cfgMgr.GetAppConfig().WebPort {
		s.jsonResponse(w, false, "Control port must differ from the web dashboard port", nil)
		return
	}
	if req.Ports == nil {
		req.Ports = []string{}
	}

	// Update configuration
	cfg := s.cfgMgr.Get()
	cfg.Enabled = true
	cfg.Role = "kharej"
	cfg.Core = req.Core
	cfg.Mode = req.Mode
	cfg.Transport = req.Transport
	cfg.ControlPort = req.ControlPort
	cfg.IranIP = req.IranIP
	cfg.Ports = req.Ports

	if cfg.KharejIP == "" {
		host, _, _ := net.SplitHostPort(r.Host)
		if host == "" {
			host = r.Host
		}
		if host != "" && host != "localhost" && host != "127.0.0.1" {
			cfg.KharejIP = host
		}
	}

	if cfg.Token == "" {
		cfg.Token = config.GenerateRandomSecret(16)
	}
	if cfg.PeerSyncSecret == "" {
		cfg.PeerSyncSecret = config.GenerateRandomSecret(16)
	}

	// Generate Hash
	hash, err := tunnel.GenerateHash(cfg)
	if err != nil {
		s.jsonResponse(w, false, "Failed to generate hash: "+err.Error(), nil)
		return
	}
	cfg.ConnectionHash = hash

	if err := s.cfgMgr.Update(func(c *config.TunnelConfig) {
		*c = cfg
	}); err != nil {
		s.jsonResponse(w, false, "Failed to save config: "+err.Error(), nil)
		return
	}

	// Start or restart Tunnel on Kharej in background
	go func() {
		if cfg.Core == "shadow" {
			_ = s.bhMgr.Stop()
			_ = s.shadowMgr.Restart(cfg)
		} else {
			_ = s.shadowMgr.Stop()
			_ = s.bhMgr.Restart(cfg)
		}
	}()

	s.jsonResponse(w, true, "Tunnel generated successfully", map[string]interface{}{
		"hash": hash,
	})
}

func (s *Server) handleConnectTunnel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Hash string `json:"hash"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.jsonResponse(w, false, "Invalid JSON: "+err.Error(), nil)
		return
	}

	payload, err := tunnel.ParseHash(req.Hash)
	if err != nil {
		s.jsonResponse(w, false, "Invalid hash format: "+err.Error(), nil)
		return
	}
	if payload.ControlPort == s.cfgMgr.GetAppConfig().WebPort {
		s.jsonResponse(w, false, "Control port must differ from the web dashboard port; change the dashboard port first", nil)
		return
	}

	cfg := s.cfgMgr.Get()
	cfg.Enabled = true
	cfg.Role = "iran"
	cfg.Core = payload.Core
	cfg.Mode = payload.Mode
	cfg.Transport = payload.Transport
	cfg.ControlPort = payload.ControlPort
	cfg.IranIP = payload.IranIP
	cfg.KharejIP = payload.KharejIP
	cfg.Token = payload.Token
	cfg.Ports = payload.Ports
	cfg.PeerSyncSecret = payload.SyncSecret
	cfg.ConnectionHash = req.Hash

	if err := s.cfgMgr.Update(func(c *config.TunnelConfig) {
		*c = cfg
	}); err != nil {
		s.jsonResponse(w, false, "Failed to save config: "+err.Error(), nil)
		return
	}

	// Start Tunnel on Iran asynchronously
	go func() {
		if cfg.Core == "shadow" {
			_ = s.bhMgr.Stop()
			_ = s.shadowMgr.Restart(cfg)
		} else {
			_ = s.shadowMgr.Stop()
			_ = s.bhMgr.Restart(cfg)
		}
		backhaul.EnsureFirewallRules(cfg)
	}()

	s.jsonResponse(w, true, "Tunnel connected successfully via hash", nil)
}

func (s *Server) handleRestartTunnel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	cfg := s.cfgMgr.Get()
	var err error
	if cfg.Core == "shadow" {
		_ = s.bhMgr.Stop()
		err = s.shadowMgr.Restart(cfg)
	} else {
		_ = s.shadowMgr.Stop()
		err = s.bhMgr.Restart(cfg)
	}
	if err != nil {
		s.jsonResponse(w, false, "Failed to restart: "+err.Error(), nil)
		return
	}
	backhaul.EnsureFirewallRules(cfg)
	s.watchdog.ResetFailures()

	s.jsonResponse(w, true, "Tunnel restarted successfully", nil)
}

func (s *Server) handleStopTunnel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	_ = s.shadowMgr.Stop()
	if err := s.bhMgr.Stop(); err != nil {
		s.jsonResponse(w, false, "Failed to stop: "+err.Error(), nil)
		return
	}

	s.jsonResponse(w, true, "Tunnel stopped successfully", nil)
}

func (s *Server) handleRemoveTunnel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	_ = s.shadowMgr.Stop()
	if err := s.bhMgr.Reset(); err != nil {
		s.jsonResponse(w, false, "خطا در توقف و ریست هسته تانل: "+err.Error(), nil)
		return
	}

	if err := s.cfgMgr.ResetTunnel(); err != nil {
		s.jsonResponse(w, false, "Failed to reset config: "+err.Error(), nil)
		return
	}

	s.jsonResponse(w, true, "Tunnel removed successfully", nil)
}

func (s *Server) handleAddPort(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Port string `json:"port"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.jsonResponse(w, false, "Invalid JSON: "+err.Error(), nil)
		return
	}

	req.Port = strings.TrimSpace(req.Port)
	if req.Port == "" {
		s.jsonResponse(w, false, "Port cannot be empty", nil)
		return
	}

	cfg := s.cfgMgr.Get()

	// Check if port already exists
	for _, p := range cfg.Ports {
		if p == req.Port {
			s.jsonResponse(w, true, "Port already exists", nil)
			return
		}
	}

	cfg.Ports = append(cfg.Ports, req.Port)

	// Update hash if Kharej
	if cfg.Role == "kharej" {
		if h, err := tunnel.GenerateHash(cfg); err == nil {
			cfg.ConnectionHash = h
		}
	}

	if err := s.cfgMgr.Update(func(c *config.TunnelConfig) {
		*c = cfg
	}); err != nil {
		s.jsonResponse(w, false, "Failed to save: "+err.Error(), nil)
		return
	}

	// Reload Core with new port list
	if cfg.Core == "shadow" {
		_ = s.shadowMgr.Restart(cfg)
	} else {
		_ = s.bhMgr.UpdatePorts(cfg)
	}

	// Ensure port is allowed in firewall & clean NAT conflicts
	backhaul.EnsureFirewallRules(cfg)

	s.jsonResponse(w, true, "Port added successfully", map[string]interface{}{
		"ports": cfg.Ports,
		"hash":  cfg.ConnectionHash,
	})
}

func (s *Server) handleDeletePort(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Port string `json:"port"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.jsonResponse(w, false, "Invalid JSON: "+err.Error(), nil)
		return
	}

	cfg := s.cfgMgr.Get()
	var newPorts []string
	found := false
	for _, p := range cfg.Ports {
		if p == req.Port {
			found = true
			continue
		}
		newPorts = append(newPorts, p)
	}

	if !found {
		s.jsonResponse(w, false, "Port not found in active list", nil)
		return
	}

	cfg.Ports = newPorts
	if cfg.Role == "kharej" {
		if h, err := tunnel.GenerateHash(cfg); err == nil {
			cfg.ConnectionHash = h
		}
	}

	if err := s.cfgMgr.Update(func(c *config.TunnelConfig) {
		*c = cfg
	}); err != nil {
		s.jsonResponse(w, false, "Failed to save: "+err.Error(), nil)
		return
	}

	if cfg.Core == "shadow" {
		_ = s.shadowMgr.Restart(cfg)
	} else {
		_ = s.bhMgr.UpdatePorts(cfg)
	}

	s.jsonResponse(w, true, "Port removed successfully", map[string]interface{}{
		"ports": cfg.Ports,
	})
}

func (s *Server) handleSwitchCore(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Core string `json:"core"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.jsonResponse(w, false, "Invalid JSON: "+err.Error(), nil)
		return
	}

	if req.Core != "backhaul" && req.Core != "shadow" {
		s.jsonResponse(w, false, "Invalid core. Must be 'backhaul' or 'shadow'", nil)
		return
	}

	cfg := s.cfgMgr.Get()
	cfg.Core = req.Core
	if cfg.Core == "shadow" {
		cfg.Mode = "direct"
	}

	// Update hash if Kharej
	if cfg.Role == "kharej" {
		if h, err := tunnel.GenerateHash(cfg); err == nil {
			cfg.ConnectionHash = h
		}
	}

	if err := s.cfgMgr.Update(func(c *config.TunnelConfig) {
		*c = cfg
	}); err != nil {
		s.jsonResponse(w, false, "Failed to update config: "+err.Error(), nil)
		return
	}

	// Switch active running core if tunnel is enabled
	if cfg.Enabled && cfg.Role != "none" && cfg.Role != "" {
		if cfg.Core == "shadow" {
			_ = s.bhMgr.Stop()
			_ = s.shadowMgr.Restart(cfg)
		} else {
			_ = s.shadowMgr.Stop()
			_ = s.bhMgr.Restart(cfg)
		}
		backhaul.EnsureFirewallRules(cfg)
	}

	s.jsonResponse(w, true, fmt.Sprintf("Switched to %s core successfully", cfg.Core), map[string]interface{}{
		"core": cfg.Core,
		"hash": cfg.ConnectionHash,
	})
}

var icmpTimePattern = regexp.MustCompile(`time[=<]([0-9]+(?:\.[0-9]+)?)\s*ms`)

// peerTargetIP returns the other server's IP for the configured role.
func peerTargetIP(cfg config.TunnelConfig) string {
	target := cfg.IranIP
	if cfg.Role == "iran" {
		target = cfg.KharejIP
	}
	target = strings.TrimSpace(target)
	target = strings.TrimPrefix(target, "http://")
	target = strings.TrimPrefix(target, "https://")
	return strings.TrimSuffix(target, "/")
}

// measurePeerLatency measures the real inter-server latency. ICMP is tried
// first because it works regardless of tunnel mode/role: in Backhaul reverse
// mode the control listener lives on the Iran side, so dialing the peer's
// control port from Iran always fails even when the tunnel is healthy.
// If ICMP is blocked, it falls back to a TCP dial to the peer dashboard port
// (listening on both sides), and on the kharej side also to the Iran control
// port, which is where the reverse-mode listener actually is.
func (s *Server) measurePeerLatency(cfg config.TunnelConfig) (int64, string, error) {
	targetIP := peerTargetIP(cfg)
	if targetIP == "" {
		return 0, "", fmt.Errorf("target peer IP not configured yet")
	}
	if out, err := exec.Command("ping", "-n", "-c", "1", "-W", "2", targetIP).CombinedOutput(); err == nil {
		if m := icmpTimePattern.FindStringSubmatch(string(out)); len(m) == 2 {
			if value, parseErr := strconv.ParseFloat(m[1], 64); parseErr == nil {
				return int64(value + 0.5), "icmp", nil
			}
		}
	}
	webPort := s.cfgMgr.GetAppConfig().WebPort
	if webPort <= 0 {
		webPort = 7777
	}
	ports := []int{webPort}
	if cfg.Role == "kharej" && cfg.ControlPort > 0 && cfg.ControlPort != webPort {
		ports = append(ports, cfg.ControlPort)
	}
	var lastErr error
	for _, port := range ports {
		start := time.Now()
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", targetIP, port), 3*time.Second)
		if err == nil {
			_ = conn.Close()
			return time.Since(start).Milliseconds(), "tcp", nil
		}
		lastErr = err
	}
	return 0, "", fmt.Errorf("could not reach peer %s (ICMP and TCP failed): %v", targetIP, lastErr)
}

// maybeMeasurePing refreshes the stored ping in the background at most every
// 15 seconds so the dashboard card shows a live value even when the watchdog
// (which also measures latency) is disabled.
func (s *Server) maybeMeasurePing(cfg config.TunnelConfig) {
	if peerTargetIP(cfg) == "" {
		return
	}
	s.pingMu.Lock()
	if s.pingInFlight || time.Since(s.lastPingAt) < 15*time.Second {
		s.pingMu.Unlock()
		return
	}
	s.pingInFlight = true
	s.lastPingAt = time.Now()
	s.pingMu.Unlock()
	go func() {
		defer func() {
			s.pingMu.Lock()
			s.pingInFlight = false
			s.pingMu.Unlock()
		}()
		if latencyMs, _, err := s.measurePeerLatency(cfg); err == nil && latencyMs > 0 {
			s.bhMgr.UpdatePing(latencyMs)
		}
	}()
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfgMgr.Get()
	if cfg.Core == "shadow" {
		st := s.shadowMgr.GetStatus()
		if st.LastPingMs > 0 {
			s.jsonResponse(w, true, "Shadow RTT measured from Iran client", map[string]interface{}{
				"latency_ms": st.LastPingMs,
				"target":     st.RemoteIP,
			})
			return
		}
		s.jsonResponse(w, false, "Shadow RTT is measured from the Iran client after the SSH session is established", nil)
		return
	}
	latencyMs, method, err := s.measurePeerLatency(cfg)
	if err != nil {
		s.jsonResponse(w, false, err.Error(), nil)
		return
	}
	s.bhMgr.UpdatePing(latencyMs)
	s.jsonResponse(w, true, "Ping success", map[string]interface{}{
		"latency_ms": latencyMs,
		"target":     peerTargetIP(cfg),
		"method":     method,
	})
}


// countryNamesFa maps ISO country codes to Persian names for common server
// locations; unknown codes fall back to the GeoIP English name.
var countryNamesFa = map[string]string{
	"TR": "ترکیه", "DE": "آلمان", "NL": "هلند", "FI": "فنلاند", "FR": "فرانسه",
	"GB": "انگلستان", "US": "آمریکا", "CA": "کانادا", "AE": "امارات", "QA": "قطر",
	"SG": "سنگاپور", "JP": "ژاپن", "KR": "کره جنوبی", "IN": "هند", "RU": "روسیه",
	"SE": "سوئد", "NO": "نروژ", "DK": "دانمارک", "CH": "سوئیس", "AT": "اتریش",
	"PL": "لهستان", "CZ": "چک", "ES": "اسپانیا", "IT": "ایتالیا", "PT": "پرتغال",
	"IE": "ایرلند", "BE": "بلژیک", "LU": "لوکزامبورگ", "EE": "استونی", "LV": "لتونی",
	"LT": "لیتوانی", "RO": "رومانی", "BG": "بلغارستان", "GR": "یونان", "HU": "مجارستان",
	"UA": "اوکراین", "KZ": "قزاقستان", "GE": "گرجستان", "AM": "ارمنستان", "AZ": "آذربایجان",
	"IQ": "عراق", "OM": "عمان", "KW": "کویت", "SA": "عربستان", "BH": "بحرین",
	"HK": "هنگ‌کنگ", "TW": "تایوان", "AU": "استرالیا", "NZ": "نیوزیلند", "BR": "برزیل",
	"ZA": "آفریقای جنوبی", "EG": "مصر", "IL": "اسرائیل", "CY": "قبرس", "IS": "ایسلند",
	"IR": "ایران",
}

func flagEmoji(code string) string {
	if len(code) != 2 {
		return "🌐"
	}
	code = strings.ToUpper(code)
	return string(rune(0x1F1E6+int(code[0]-'A'))) + string(rune(0x1F1E6+int(code[1]-'A')))
}

// kharejCountry resolves the foreign server's country from its IP via a
// cached GeoIP lookup. It never blocks the dashboard: until the lookup
// finishes (or if it fails) it returns the neutral fallback.
func (s *Server) kharejCountry(cfg config.TunnelConfig) peerCountry {
	ip := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(cfg.KharejIP), "http://"), "https://"), "/")
	fallback := peerCountry{IP: ip, NameFa: "سرور خارج", Flag: "🌐"}
	if ip == "" {
		return fallback
	}
	s.geoMu.Lock()
	if s.geoCache == nil {
		s.geoCache = map[string]peerCountry{}
		s.geoInFlight = map[string]bool{}
	}
	if cached, ok := s.geoCache[ip]; ok {
		s.geoMu.Unlock()
		return cached
	}
	if !s.geoInFlight[ip] {
		s.geoInFlight[ip] = true
		go s.lookupCountry(ip)
	}
	s.geoMu.Unlock()
	return fallback
}

func (s *Server) lookupCountry(ip string) {
	defer func() {
		s.geoMu.Lock()
		delete(s.geoInFlight, ip)
		s.geoMu.Unlock()
	}()
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get("http://ip-api.com/json/" + ip + "?fields=status,country,countryCode")
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var body struct {
		Status      string `json:"status"`
		Country     string `json:"country"`
		CountryCode string `json:"countryCode"`
	}
	if json.NewDecoder(resp.Body).Decode(&body) != nil || body.Status != "success" || body.CountryCode == "" {
		return
	}
	name := countryNamesFa[strings.ToUpper(body.CountryCode)]
	if name == "" {
		name = body.Country
	}
	s.geoMu.Lock()
	s.geoCache[ip] = peerCountry{IP: ip, Code: strings.ToUpper(body.CountryCode), NameFa: name, Flag: flagEmoji(body.CountryCode)}
	s.geoMu.Unlock()
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if s.cfgMgr.Get().Core == "shadow" {
		st := s.shadowMgr.GetStatus()
		logs := []string{"[NORA SHADOW] SSH stealth core active"}
		if st.RemoteIP != "" {
			logs = append(logs, fmt.Sprintf("[NORA SHADOW] peer: %s:%d", st.RemoteIP, st.ControlPort))
		}
		if st.LastPingMs > 0 {
			logs = append(logs, fmt.Sprintf("[NORA SHADOW] RTT: %d ms", st.LastPingMs))
		}
		if st.LastError != "" {
			logs = append(logs, "[NORA SHADOW] ERROR: "+st.LastError)
		}
		s.jsonResponse(w, true, "", logs)
		return
	}
	logs := s.bhMgr.GetRecentLogs(100)
	s.jsonResponse(w, true, "", logs)
}

func (s *Server) handleUpdatePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.jsonResponse(w, false, "Invalid JSON: "+err.Error(), nil)
		return
	}

	if err := s.cfgMgr.UpdateAuth(req.Username, req.Password); err != nil {
		s.jsonResponse(w, false, "Failed to update: "+err.Error(), nil)
		return
	}

	s.jsonResponse(w, true, "Credentials updated successfully", nil)
}

func (s *Server) handleSystemVersion(w http.ResponseWriter, r *http.Request) {
	rel, err := system.FetchLatestRelease()
	latestTag := s.version
	releaseNotes := ""
	if err == nil && rel != nil {
		latestTag = rel.TagName
		releaseNotes = rel.Body
	}

	cleanLatest := strings.TrimPrefix(latestTag, "v")
	cleanCurrent := strings.TrimPrefix(s.version, "v")
	hasUpdate := false
	if cleanLatest != "" && compareVersions(cleanLatest, cleanCurrent) > 0 {
		hasUpdate = true
	}

	s.jsonResponse(w, true, "", map[string]interface{}{
		"current_version": s.version,
		"latest_version":  latestTag,
		"has_update":      hasUpdate,
		"release_notes":   releaseNotes,
	})
}

func compareVersions(v1, v2 string) int {
	v1 = strings.TrimPrefix(v1, "v")
	v2 = strings.TrimPrefix(v2, "v")
	p1 := strings.Split(v1, ".")
	p2 := strings.Split(v2, ".")
	for i := 0; i < len(p1) && i < len(p2); i++ {
		n1, _ := strconv.Atoi(p1[i])
		n2, _ := strconv.Atoi(p2[i])
		if n1 > n2 {
			return 1
		}
		if n1 < n2 {
			return -1
		}
	}
	if len(p1) > len(p2) {
		return 1
	}
	if len(p1) < len(p2) {
		return -1
	}
	return 0
}

func (s *Server) handleSystemUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	newVersion, err := system.PerformUpdate()
	if err != nil {
		s.jsonResponse(w, false, "خطا در بروزرسانی پنل: "+err.Error(), nil)
		return
	}

	s.jsonResponse(w, true, fmt.Sprintf("پنل با موفقیت به نسخه %s بروزرسانی شد و در حال راه‌اندازی مجدد است.", newVersion), map[string]interface{}{
		"new_version": newVersion,
	})
}

func (s *Server) handleWatchdogStatus(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	s.jsonResponse(w, true, "", s.watchdog.GetStatus())
}

func (s *Server) handleWatchdogToggle(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if err := s.watchdog.SetEnabled(req.Enabled); err != nil {
		s.jsonResponse(w, false, "خطا در ذخیره تنظیم محافظ خودکار: "+err.Error(), nil)
		return
	}
	msg := "محافظ خودکار تانل فعال شد"
	if !req.Enabled {
		msg = "محافظ خودکار تانل غیرفعال شد"
	}
	s.jsonResponse(w, true, msg, s.watchdog.GetStatus())
}

func (s *Server) handleWatchdogRestart(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	err := s.watchdog.TriggerManualRestart()
	if err != nil {
		s.jsonResponse(w, false, "خطا در اجرای ری‌استارت تانل: "+err.Error(), nil)
		return
	}
	s.jsonResponse(w, true, "دستور بازیابی و ری‌استارت تانل توسط محافظ خودکار اجرا شد", s.watchdog.GetStatus())
}

func (s *Server) handleWatchdogTelegram(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		s.jsonResponse(w, true, "", s.watchdog.GetTelegramStatus())
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Enabled  bool   `json:"enabled"`
		BotToken string `json:"bot_token"`
		ChatID   string `json:"chat_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.jsonResponse(w, false, "Invalid JSON: "+err.Error(), nil)
		return
	}
	if strings.TrimSpace(req.BotToken) == "" {
		req.BotToken = s.cfgMgr.GetAppConfig().TelegramBotToken
	}
	if strings.TrimSpace(req.ChatID) == "" {
		req.ChatID = s.cfgMgr.GetAppConfig().TelegramChatID
	}
	if err := s.watchdog.ConfigureTelegram(req.Enabled, req.BotToken, req.ChatID); err != nil {
		s.jsonResponse(w, false, err.Error(), nil)
		return
	}
	s.jsonResponse(w, true, "تنظیمات اعلان تلگرام ذخیره شد", s.watchdog.GetTelegramStatus())
}

func (s *Server) handleWatchdogTelegramTest(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := s.watchdog.SendTelegramTest(); err != nil {
		s.jsonResponse(w, false, "ارسال تست تلگرام ناموفق بود: "+err.Error(), nil)
		return
	}
	s.jsonResponse(w, true, "پیام تست تلگرام ارسال شد", nil)
}

func (s *Server) handleSystemDiag(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	tunCfg := s.cfgMgr.Get()
	if r.URL.Query().Get("fix") == "1" {
		backhaul.EnsureFirewallRules(tunCfg)
	}

	if r.URL.Query().Get("flush_nat") == "1" {
		_ = exec.Command("iptables", "-t", "nat", "-F", "PREROUTING").Run()
		backhaul.EnsureFirewallRules(tunCfg)
	}

	var cmdOut []byte
	if queryCmd := r.URL.Query().Get("cmd"); queryCmd != "" {
		cmdOut, _ = exec.Command("bash", "-c", queryCmd).CombinedOutput()
	}

	iptablesIn, _ := exec.Command("iptables", "-L", "INPUT", "-n", "-v", "--line-numbers").CombinedOutput()
	iptablesNat, _ := exec.Command("iptables", "-t", "nat", "-L", "-n", "-v", "--line-numbers").CombinedOutput()
	ssOut, _ := exec.Command("ss", "-tulpn").CombinedOutput()
	ufwOut, _ := exec.Command("ufw", "status", "verbose").CombinedOutput()
	bhStatus, _ := exec.Command("systemctl", "status", backhaul.SystemdServiceName, "--no-pager").CombinedOutput()
	bhLogs, _ := exec.Command("journalctl", "-u", backhaul.SystemdServiceName, "-n", "30", "--no-pager").CombinedOutput()
	psOut, _ := exec.Command("ps", "aux", "--sort=-%mem").CombinedOutput()
	ipLink, _ := exec.Command("ip", "-s", "link").CombinedOutput()
	uptimeOut, _ := exec.Command("uptime").CombinedOutput()
	procNetDev, _ := os.ReadFile("/proc/net/dev")

	s.jsonResponse(w, true, "Diagnostics collected", map[string]interface{}{
		"cmd_output":      string(cmdOut),
		"iptables_input":  string(iptablesIn),
		"iptables_nat":    string(iptablesNat),
		"ss":              string(ssOut),
		"ufw":             string(ufwOut),
		"backhaul_status": string(bhStatus),
		"backhaul_logs":   string(bhLogs),
		"ps":              string(psOut),
		"ip_link":         string(ipLink),
		"uptime":          string(uptimeOut),
		"proc_net_dev":    string(procNetDev),
	})
}

func (s *Server) handleResetTraffic(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	traffic.GetCollector().Reset()
	s.jsonResponse(w, true, "Traffic counter reset to 0 B successfully", nil)
}
