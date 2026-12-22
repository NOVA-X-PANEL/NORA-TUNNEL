package watchdog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NOVA-X-PANEL/NORA-TUNNEL/internal/backhaul"
	"github.com/NOVA-X-PANEL/NORA-TUNNEL/internal/config"
	"github.com/NOVA-X-PANEL/NORA-TUNNEL/internal/shadow"
	"github.com/NOVA-X-PANEL/NORA-TUNNEL/internal/traffic"
)

type Status struct {
	Enabled             bool      `json:"enabled"`
	Active              bool      `json:"active"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
	FailureThreshold    int       `json:"failure_threshold"`
	CheckIntervalSec    int       `json:"check_interval_sec"`
	LastCheck           time.Time `json:"last_check"`
	LastSuccess         time.Time `json:"last_success"`
	LastAutoRestart     time.Time `json:"last_auto_restart"`
	AutoRestartCount    int64     `json:"auto_restart_count"`
	LastPingMs          int64     `json:"last_ping_ms"`
	LastMessage         string    `json:"last_message"`
	TelegramConfigured  bool      `json:"telegram_configured"`
	TelegramEnabled     bool      `json:"telegram_enabled"`
	TelegramChatID      string    `json:"telegram_chat_id"`
}

type TelegramStatus struct {
	Configured bool   `json:"configured"`
	Enabled    bool   `json:"enabled"`
	ChatID     string `json:"chat_id"`
}

type Watchdog struct {
	cfgMgr    *config.Manager
	bhMgr     *backhaul.Manager
	shadowMgr *shadow.Manager

	mu                  sync.RWMutex
	enabled             bool
	failureThreshold    int
	checkInterval       time.Duration
	cooldown            time.Duration
	consecutiveFailures int
	consecutiveRestarts int
	autoRestartCount    int64
	lastCheck           time.Time
	lastSuccess         time.Time
	lastAutoRestart     time.Time
	lastPingMs          int64
	lastMessage         string
	outageNotified      bool

	ctx    context.Context
	cancel context.CancelFunc
}

func NewWatchdog(cfgMgr *config.Manager, bhMgr *backhaul.Manager, shadowMgr *shadow.Manager) *Watchdog {
	ctx, cancel := context.WithCancel(context.Background())
	enabled := cfgMgr.GetAppConfig().WatchdogEnabled
	lastMessage := "محافظ خودکار غیرفعال است"
	if enabled {
		lastMessage = "سامانه محافظ خودکار نورا فعال است"
	}
	return &Watchdog{
		cfgMgr:           cfgMgr,
		bhMgr:            bhMgr,
		shadowMgr:        shadowMgr,
		enabled:          enabled,
		failureThreshold: 4, // 4 failures * 6s = 24 seconds of confirmed persistent outage
		checkInterval:    6 * time.Second,
		cooldown:         25 * time.Second,
		lastPingMs:       -1,
		lastMessage:      lastMessage,
		ctx:              ctx,
		cancel:           cancel,
	}
}

func (w *Watchdog) Start() {
	go w.checkOnce()
	go w.loop()
	log.Printf("[NORA-WATCHDOG] Self-healing Watchdog started (interval: %v, threshold: %d probes)", w.checkInterval, w.failureThreshold)
}

func (w *Watchdog) Stop() {
	if w.cancel != nil {
		w.cancel()
	}
}

func (w *Watchdog) SetEnabled(enabled bool) error {
	if err := w.cfgMgr.UpdateApp(func(c *config.AppConfig) {
		c.WatchdogEnabled = enabled
	}); err != nil {
		return err
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	w.enabled = enabled
	if enabled {
		w.lastMessage = "محافظ خودکار فعال شد"
	} else {
		w.lastMessage = "محافظ خودکار غیرفعال شد"
	}
	return nil
}

func (w *Watchdog) GetTelegramStatus() TelegramStatus {
	cfg := w.cfgMgr.GetAppConfig()
	return TelegramStatus{
		Configured: strings.TrimSpace(cfg.TelegramBotToken) != "" && strings.TrimSpace(cfg.TelegramChatID) != "",
		Enabled:    cfg.TelegramEnabled,
		ChatID:     strings.TrimSpace(cfg.TelegramChatID),
	}
}

func (w *Watchdog) ConfigureTelegram(enabled bool, botToken, chatID string) error {
	botToken = strings.TrimSpace(botToken)
	chatID = strings.TrimSpace(chatID)
	if enabled && (botToken == "" || chatID == "") {
		return fmt.Errorf("bot token and chat ID are required when Telegram notifications are enabled")
	}
	return w.cfgMgr.UpdateApp(func(c *config.AppConfig) {
		c.TelegramEnabled = enabled
		c.TelegramBotToken = botToken
		c.TelegramChatID = chatID
	})
}

func (w *Watchdog) SendTelegramTest() error {
	return w.sendTelegram("✅ تست موفق NORA TUNNEL\nاعلان‌های Watchdog تلگرام فعال هستند.")
}

func (w *Watchdog) sendTelegram(message string) error {
	cfg := w.cfgMgr.GetAppConfig()
	if !cfg.TelegramEnabled || strings.TrimSpace(cfg.TelegramBotToken) == "" || strings.TrimSpace(cfg.TelegramChatID) == "" {
		return fmt.Errorf("Telegram notifications are not configured")
	}
	body, err := json.Marshal(map[string]string{"chat_id": strings.TrimSpace(cfg.TelegramChatID), "text": message})
	if err != nil {
		return err
	}
	url := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", strings.TrimSpace(cfg.TelegramBotToken))
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Telegram API returned HTTP %s", resp.Status)
	}
	return nil
}

func (w *Watchdog) notifyTelegram(message string) {
	if err := w.sendTelegram(message); err != nil {
		log.Printf("[NORA-WATCHDOG] Telegram notification failed: %v", err)
	}
}

func (w *Watchdog) ResetFailures() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.consecutiveFailures = 0
}

func (w *Watchdog) TriggerManualRestart() error {
	w.mu.Lock()
	cfg := w.cfgMgr.Get()
	w.consecutiveFailures = 0
	w.lastAutoRestart = time.Now()
	w.mu.Unlock()

	if cfg.Core == "shadow" {
		return w.shadowMgr.Restart(cfg)
	}
	return w.bhMgr.Restart(cfg)
}

func (w *Watchdog) GetStatus() Status {
	w.mu.RLock()
	defer w.mu.RUnlock()

	cfg := w.cfgMgr.Get()
	tg := w.GetTelegramStatus()
	active := cfg.Enabled && cfg.Role != "" && cfg.Role != "none"

	return Status{
		Enabled:             w.enabled,
		Active:              active,
		ConsecutiveFailures: w.consecutiveFailures,
		FailureThreshold:    w.failureThreshold,
		CheckIntervalSec:    int(w.checkInterval.Seconds()),
		LastCheck:           w.lastCheck,
		LastSuccess:         w.lastSuccess,
		LastAutoRestart:     w.lastAutoRestart,
		AutoRestartCount:    w.autoRestartCount,
		LastPingMs:          w.lastPingMs,
		LastMessage:         w.lastMessage,
		TelegramConfigured:  tg.Configured,
		TelegramEnabled:     tg.Enabled,
		TelegramChatID:      tg.ChatID,
	}
}

func (w *Watchdog) loop() {
	ticker := time.NewTicker(w.checkInterval)
	defer ticker.Stop()
	reportTicker := time.NewTicker(10 * time.Minute)
	defer reportTicker.Stop()

	for {
		select {
		case <-w.ctx.Done():
			return
		case <-ticker.C:
			w.checkOnce()
		case <-reportTicker.C:
			go w.sendPeriodicReport()
		}
	}
}

func (w *Watchdog) sendPeriodicReport() {
	cfg := w.cfgMgr.Get()
	w.mu.RLock()
	connected := cfg.Enabled && cfg.Role != "" && cfg.Role != "none" && w.lastPingMs >= 0 && w.consecutiveFailures == 0
	lastPing := w.lastPingMs
	w.mu.RUnlock()

	stats := traffic.GetCollector().GetStats()
	state := "❌ قطع"
	if connected {
		state = "✅ متصل"
	}
	message := fmt.Sprintf("📊 گزارش دوره‌ای NORA TUNNEL\nوضعیت تانل: %s\nنقش: %s\nهسته: %s\nمصرف دریافت (RX): %s\nمصرف ارسال (TX): %s\nمصرف کل: %s\nسرعت RX/TX: %s / %s", state, cfg.Role, cfg.Core, stats.RxFormatted, stats.TxFormatted, stats.TotalFormatted, stats.RxSpeedStr, stats.TxSpeedStr)
	if lastPing >= 0 {
		message += fmt.Sprintf("\nپینگ: %d ms", lastPing)
	}
	w.notifyTelegram(message)
}

func (w *Watchdog) checkOnce() {
	w.mu.RLock()
	isEnabled := w.enabled
	w.mu.RUnlock()

	if !isEnabled {
		return
	}

	cfg := w.cfgMgr.Get()
	if !cfg.Enabled || cfg.Role == "" || cfg.Role == "none" {
		w.mu.Lock()
		w.consecutiveFailures = 0
		w.lastPingMs = -1
		w.outageNotified = false
		w.lastSuccess = time.Time{}
		w.mu.Unlock()
		return
	}

	success, latencyMs := w.probePeer(cfg)

	w.mu.Lock()
	defer w.mu.Unlock()

	w.lastCheck = time.Now()

	if success {
		wasOutage := w.outageNotified
		firstConnection := w.lastSuccess.IsZero()
		if w.consecutiveFailures > 0 {
			log.Printf("[NORA-WATCHDOG] ✅ Tunnel connection recovered healthy (ping: %d ms)", latencyMs)
		}
		w.consecutiveFailures = 0
		w.consecutiveRestarts = 0
		w.lastPingMs = latencyMs
		w.lastSuccess = time.Now()
		w.lastMessage = fmt.Sprintf("ارتباط تانل فعال و پایدار است (پینگ: %d ms)", latencyMs)
		w.outageNotified = false
		w.bhMgr.UpdatePing(latencyMs)
		if firstConnection || wasOutage {
			verb := "دوباره برقرار شد"
			if firstConnection {
				verb = "متصل شد"
			}
			go w.notifyTelegram(fmt.Sprintf("✅ تانل NORA %s\nنقش: %s\nهسته: %s\nپینگ: %d ms", verb, cfg.Role, cfg.Core, latencyMs))
		}
		return
	}

	// Probe failed
	w.consecutiveFailures++
	w.lastPingMs = -1
	w.bhMgr.UpdatePing(-1)
	w.lastMessage = fmt.Sprintf("عدم پاسخگویی سرور مقابل (خطای متوالی: %d/%d)", w.consecutiveFailures, w.failureThreshold)
	if !w.outageNotified {
		w.outageNotified = true
		go w.notifyTelegram(fmt.Sprintf("🚨 ارتباط تانل NORA قطع شد\nنقش: %s\nهسته: %s\nاولین بررسی ناموفق ثبت شد؛ در صورت تداوم، بازیابی خودکار انجام می‌شود.", cfg.Role, cfg.Core))
	}

	// Evaluate auto-restart threshold
	if w.consecutiveFailures >= w.failureThreshold {
		now := time.Now()
		dynamicCooldown := w.getDynamicCooldown()
		if now.Sub(w.lastAutoRestart) >= dynamicCooldown {
			w.lastAutoRestart = now
			w.autoRestartCount++
			w.consecutiveRestarts++
			w.consecutiveFailures = 0
			restartNum := w.autoRestartCount

			log.Printf("[NORA-WATCHDOG] ⚠️ Tunnel drop detected (%d consecutive failures). Initiating automated self-healing restart (#%d)...", w.failureThreshold, restartNum)
			w.lastMessage = fmt.Sprintf("بازیابی خودکار #%d در حال انجام است...", restartNum)

			// Async restart to not block the watchdog ticker
			go func(c config.TunnelConfig, num int64) {
				var err error
				if c.Core == "shadow" {
					err = w.shadowMgr.Restart(c)
				} else {
					err = w.bhMgr.Restart(c)
				}

				w.mu.Lock()
				defer w.mu.Unlock()
				if err != nil {
					log.Printf("[NORA-WATCHDOG] ❌ Auto-restart #%d failed: %v", num, err)
					w.lastMessage = fmt.Sprintf("خطا در بازیابی خودکار #%d: %v", num, err)
				} else {
					log.Printf("[NORA-WATCHDOG] 🚀 Auto-restart #%d completed successfully.", num)
					w.lastMessage = fmt.Sprintf("بازیابی خودکار #%d با موفقیت تکمیل شد (%s)", num, time.Now().Format("15:04:05"))
				}
			}(cfg, restartNum)
		} else {
			log.Printf("[NORA-WATCHDOG] Cooldown active (%v remaining). Awaiting next probe window.", dynamicCooldown-now.Sub(w.lastAutoRestart).Round(time.Second))
		}
	}
}

func (w *Watchdog) getDynamicCooldown() time.Duration {
	if w.consecutiveRestarts <= 2 {
		return 25 * time.Second
	} else if w.consecutiveRestarts <= 4 {
		return 45 * time.Second
	} else if w.consecutiveRestarts <= 6 {
		return 90 * time.Second
	}
	return 120 * time.Second
}

func (w *Watchdog) probePeer(cfg config.TunnelConfig) (bool, int64) {
	if cfg.Core == "backhaul" {
		if w.bhMgr.ConnectionHealthy() {
			latency := int64(w.bhMgr.GetStatus().LastPingMs)
			if latency <= 0 {
				latency = measureICMPLatency(cfg)
			}
			if latency <= 0 {
				// ICMP is commonly blocked in datacenters. This fallback is
				// metrics-only; Backhaul logs remain the health authority.
				latency = measureControlLatency(cfg)
			}
			return true, latency
		}
		return false, -1
	}

	ctrlPort := cfg.ControlPort
	if ctrlPort <= 0 {
		ctrlPort = config.DefaultControlPort
	}

	targets := make([]string, 0, 4)

	if cfg.Role == "kharej" {
		targetIP := cfg.IranIP
		if targetIP == "" {
			return false, -1
		}
		// In reverse mode, Iran is server listening on ControlPort
		targets = append(targets, fmt.Sprintf("%s:%d", targetIP, ctrlPort))
		targets = append(targets, fmt.Sprintf("%s:7777", targetIP))
		if len(cfg.Ports) > 0 {
			cleanP := strings.TrimSpace(cfg.Ports[0])
			if strings.Contains(cleanP, "=") {
				cleanP = strings.Split(cleanP, "=")[0]
			}
			cleanP = strings.TrimSpace(cleanP)
			if cleanP != "" {
				targets = append(targets, fmt.Sprintf("%s:%s", targetIP, cleanP))
			}
		}
	} else if cfg.Role == "iran" {
		targetIP := cfg.KharejIP
		if cfg.Mode == "reverse" {
			// On Iran in reverse mode: ensure local server is bound
			targets = append(targets, fmt.Sprintf("127.0.0.1:%d", ctrlPort))
			if targetIP != "" {
				targets = append(targets, fmt.Sprintf("%s:7777", targetIP))
			}
		} else {
			// Direct mode: Kharej is server
			if targetIP == "" {
				return false, -1
			}
			targets = append(targets, fmt.Sprintf("%s:%d", targetIP, ctrlPort))
			targets = append(targets, fmt.Sprintf("%s:7777", targetIP))
		}
	}

	for _, addr := range targets {
		start := time.Now()
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err == nil {
			_ = conn.Close()
			latencyMs := time.Since(start).Milliseconds()
			return true, latencyMs
		}
	}

	return false, -1
}

var icmpLatencyPattern = regexp.MustCompile(`time[=<]([0-9]+(?:\.[0-9]+)?)\s*ms`)

// measureICMPLatency is only a metrics fallback. Handshake health is still
// determined by Backhaul logs; ICMP never controls restart decisions.
func measureICMPLatency(cfg config.TunnelConfig) int64 {
	target := cfg.KharejIP
	if cfg.Role == "kharej" {
		target = cfg.IranIP
	}
	target = strings.TrimSpace(target)
	target = strings.TrimPrefix(target, "http://")
	target = strings.TrimPrefix(target, "https://")
	target = strings.TrimSuffix(target, "/")
	if target == "" {
		return -1
	}
	out, err := exec.Command("ping", "-n", "-c", "1", "-W", "2", target).CombinedOutput()
	if err != nil {
		return -1
	}
	m := icmpLatencyPattern.FindStringSubmatch(string(out))
	if len(m) < 2 {
		return -1
	}
	value, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return -1
	}
	return int64(value + 0.5)
}

func measureControlLatency(cfg config.TunnelConfig) int64 {
	target := cfg.KharejIP
	if cfg.Role == "kharej" {
		target = cfg.IranIP
	}
	target = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(target), "http://"), "https://"), "/")
	port := cfg.ControlPort
	if port <= 0 {
		port = config.DefaultControlPort
	}
	if target == "" {
		return -1
	}
	start := time.Now()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", target, port), 3*time.Second)
	if err != nil {
		return -1
	}
	_ = conn.Close()
	return time.Since(start).Milliseconds()
}
