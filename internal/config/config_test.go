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
