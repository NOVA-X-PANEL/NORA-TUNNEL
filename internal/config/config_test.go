package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadConfigWatchdogDefaultsDisabled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	legacy := []byte(`{"web_port":7777,"username":"admin","password":"admin","tunnel":{"enabled":true,"role":"kharej","ports":["8080"]}}`)
	if err := os.WriteFile(path, legacy, 0600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if cfg.WatchdogEnabled {
		t.Fatal("expected watchdog to default to disabled for legacy configs")
	}
	if err := cfg.Save(); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	if !strings.Contains(string(data), `"watchdog_enabled": false`) {
		t.Fatalf("expected explicit watchdog_enabled=false in saved config, got:\n%s", data)
	}
}

func TestDefaultControlPortIs443AndSelectable(t *testing.T) {
	if DefaultControlPort != 443 {
		t.Fatalf("expected default control port 443, got %d", DefaultControlPort)
	}
	if got := DefaultConfig().Tunnel.ControlPort; got != 443 {
		t.Fatalf("expected new installs to default to control port 443, got %d", got)
	}
	// A legacy config without control_port falls back to 443...
	path := filepath.Join(t.TempDir(), "config.json")
	legacy := []byte(`{"web_port":7777,"tunnel":{"enabled":true,"role":"iran","ports":["8080"]}}`)
	if err := os.WriteFile(path, legacy, 0600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if cfg.Tunnel.ControlPort != 443 {
		t.Fatalf("expected legacy config without control_port to get 443, got %d", cfg.Tunnel.ControlPort)
	}
	// ...while an explicitly configured port is preserved.
	path2 := filepath.Join(t.TempDir(), "config.json")
	explicit := []byte(`{"web_port":7777,"tunnel":{"enabled":true,"role":"iran","control_port":3080,"ports":["8080"]}}`)
	if err := os.WriteFile(path2, explicit, 0600); err != nil {
		t.Fatalf("write explicit config: %v", err)
	}
	cfg2, err := LoadConfig(path2)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if cfg2.Tunnel.ControlPort != 3080 {
		t.Fatalf("expected explicit control_port 3080 to be preserved, got %d", cfg2.Tunnel.ControlPort)
	}
}
