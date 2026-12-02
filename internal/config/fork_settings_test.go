package config

import (
	"path/filepath"
	"testing"
)

func TestForkSettingsDefaultsAndUpdate(t *testing.T) {
	t.Setenv("CHATGPT2API_AUTH_KEY", "test-key")
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Account.Scheduling() != SchedulingRoundRobin {
		t.Fatal("missing scheduling mode must default to round robin")
	}
	if resilience := cfg.Resilience.Normalized(); resilience.Enabled || resilience.RetryAttempts != 2 || resilience.RetryBaseDelaySecs != 1 || resilience.RetryMaxDelaySecs != 8 || resilience.FailoverCooldownSecs != 60 {
		t.Fatalf("resilience defaults = %#v", resilience)
	}
	if _, err := cfg.Update(map[string]any{"account_scheduling_mode": "random"}); err == nil {
		t.Fatal("invalid scheduling mode accepted")
	}
	if _, err := cfg.Update(map[string]any{"upstream_resilience": map[string]any{"enabled": true, "backup_proxy_url": "ftp://proxy"}}); err == nil {
		t.Fatal("invalid backup proxy accepted")
	}
	public, err := cfg.Update(map[string]any{"account_scheduling_mode": "sequential", "upstream_resilience": map[string]any{"enabled": true, "retry_attempts": 9, "retry_base_delay_secs": 4, "retry_max_delay_secs": 2, "backup_proxy_url": "socks5://proxy:1080", "failover_cooldown_secs": 5}})
	if err != nil {
		t.Fatal(err)
	}
	if public["account_scheduling_mode"] != SchedulingSequential || cfg.Account.Scheduling() != SchedulingSequential {
		t.Fatal("scheduling mode not saved")
	}
	resilience := cfg.Resilience.Normalized()
	if !resilience.Enabled || resilience.RetryAttempts != 5 || resilience.RetryMaxDelaySecs != 4 || resilience.FailoverCooldownSecs != 10 {
		t.Fatalf("resilience not normalized: %#v", resilience)
	}
	reloaded, err := Load(path)
	if err != nil || reloaded.Account.Scheduling() != SchedulingSequential || !reloaded.Resilience.Enabled {
		t.Fatalf("settings not persisted: %v", err)
	}
}

func TestRegistrationSettings(t *testing.T) {
	t.Setenv("CHATGPT2API_AUTH_KEY", "test-key")
	cfg, err := Load(filepath.Join(t.TempDir(), "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if settings := cfg.Registration.Normalized(); settings.Enabled || settings.MinReadyAccounts != 5 || settings.AccountCapacity != 25 {
		t.Fatalf("defaults = %+v", settings)
	}
	if _, err := cfg.UpdateRegistration(map[string]any{"enabled": true}); err == nil {
		t.Fatal("enabling without base_url and api_key accepted")
	}
	if _, err := cfg.UpdateRegistration(map[string]any{"base_url": "http://user:pw@c:8765"}); err == nil {
		t.Fatal("credentials in base_url accepted")
	}
	settings, err := cfg.UpdateRegistration(map[string]any{"base_url": "http://c:8765/", "api_key": "secret", "enabled": true, "min_ready_accounts": float64(200)})
	if err != nil {
		t.Fatal(err)
	}
	if !settings.DemandEnabled || !settings.PatrolEnabled || settings.BaseURL != "http://c:8765" || settings.MinReadyAccounts != 100 {
		t.Fatalf("legacy enabled should toggle both switches: %+v", settings)
	}
	// 密钥留空保留原值；公开设置不含密钥
	settings, err = cfg.UpdateRegistration(map[string]any{"api_key": "", "patrol_enabled": false})
	if err != nil || settings.APIKey != "secret" || settings.PatrolEnabled || !settings.DemandEnabled {
		t.Fatalf("partial update = %+v, %v", settings, err)
	}
	public := cfg.Public()["registration"].(RegistrationSettings)
	if public.APIKey != "" || !public.HasAPIKey {
		t.Fatalf("public settings leaked the key: %+v", public)
	}
}
