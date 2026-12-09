package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadRequiresSessionSecret(t *testing.T) {
	t.Setenv("TU_SESSION_SECRET", "")
	t.Setenv("TU_DATA_DIR", t.TempDir())
	if _, err := Load(); err == nil {
		t.Fatal("Load without TU_SESSION_SECRET should fail")
	}
}

func TestLoadAcceptsSessionSecret(t *testing.T) {
	t.Setenv("TU_SESSION_SECRET", "test-secret")
	t.Setenv("TU_DATA_DIR", t.TempDir())
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SessionSecret != "test-secret" {
		t.Fatalf("secret = %q", cfg.SessionSecret)
	}
}

func TestLoadRequiresHostUserForNsenter(t *testing.T) {
	t.Setenv("TU_SESSION_SECRET", "test-secret")
	t.Setenv("TU_DATA_DIR", t.TempDir())
	t.Setenv("TU_LOCAL_TARGET_MODE", "nsenter")
	t.Setenv("TU_HOST_USER", "")
	if _, err := Load(); err == nil {
		t.Fatal("nsenter without TU_HOST_USER should fail")
	}
}

func TestLoadTomlRateAndProxyKeys(t *testing.T) {
	dir := t.TempDir()
	body := []byte("session.secret = \"test-secret\"\nrate.read_per_min = \"31\"\nrate.mutate_per_min = \"17\"\ntrusted.proxy = \"loopback\"\n")
	if err := os.WriteFile(filepath.Join(dir, "terminu.toml"), body, 0o600); err != nil {
		t.Fatalf("write toml: %v", err)
	}
	t.Setenv("TU_DATA_DIR", dir)
	t.Setenv("TU_SESSION_SECRET", "")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateReadPerMin != 31 || cfg.RateMutatePerMin != 17 || cfg.TrustedProxy != "loopback" {
		t.Fatalf("rate/proxy = %d/%d/%q", cfg.RateReadPerMin, cfg.RateMutatePerMin, cfg.TrustedProxy)
	}
}

func TestLoadTomlHostPlacementFeedsSessionHostUser(t *testing.T) {
	dir := t.TempDir()
	body := []byte(`session.secret = "test-secret"
local.target_mode = "host"
host.user = "operator"
`)
	if err := os.WriteFile(filepath.Join(dir, "terminu.toml"), body, 0o600); err != nil {
		t.Fatalf("write toml: %v", err)
	}
	t.Setenv("TU_DATA_DIR", dir)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SessionHostUser() != "operator" {
		t.Fatalf("SessionHostUser = %q, want TOML host.user", cfg.SessionHostUser())
	}
}

func TestSessionHostUserOnlyAppliesToHostPlacement(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want string
	}{
		{"container", ""},
		{"host", "operator"},
		{"nsenter", "operator"},
	} {
		c := &Config{LocalTargetMode: tc.mode, HostUser: "operator"}
		if got := c.SessionHostUser(); got != tc.want {
			t.Errorf("mode %s: SessionHostUser = %q, want %q", tc.mode, got, tc.want)
		}
	}
}

func TestLoadTomlHostHomeAndValidation(t *testing.T) {
	dir := t.TempDir()
	body := []byte(`session.secret = "test-secret"
local.target_mode = "nsenter"
host.user = "operator"
host.home = "/srv/operator"
`)
	if err := os.WriteFile(filepath.Join(dir, "terminu.toml"), body, 0o600); err != nil {
		t.Fatalf("write toml: %v", err)
	}
	t.Setenv("TU_DATA_DIR", dir)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HostHome != "/srv/operator" || cfg.HostPlacement().Home() != "/srv/operator" {
		t.Fatalf("host home = %q effective %q", cfg.HostHome, cfg.HostPlacement().Home())
	}

	bad := t.TempDir()
	body = []byte(`session.secret = "test-secret"
host.home = "relative/home"
`)
	if err := os.WriteFile(filepath.Join(bad, "terminu.toml"), body, 0o600); err != nil {
		t.Fatalf("write bad toml: %v", err)
	}
	t.Setenv("TU_DATA_DIR", bad)
	if _, err := Load(); err == nil {
		t.Fatal("relative TU_HOST_HOME should fail validation")
	}
}

func TestHostHomeIgnoredWithoutHostPlacementUser(t *testing.T) {
	c := &Config{LocalTargetMode: "container", HostHome: "/srv/operator"}
	pl := c.HostPlacement()
	if pl.User != "" || pl.HomeDir != "" {
		t.Fatalf("container placement = %+v, want no host user/home override", pl)
	}
}

func TestLoadPromptBuilderKnobs(t *testing.T) {
	t.Setenv("TU_SESSION_SECRET", "test-secret")
	t.Setenv("TU_DATA_DIR", t.TempDir())
	t.Setenv("TU_PROMPT_BUILDER_ENABLED", "true")
	t.Setenv("TU_PROMPT_BUILDER_MCP_CONFIG_MAX_KB", "128")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.PromptBuilderEnabled || cfg.PromptBuilderMCPConfigMaxKB != 128 {
		t.Fatalf("prompt builder config = %v/%d", cfg.PromptBuilderEnabled, cfg.PromptBuilderMCPConfigMaxKB)
	}

	t.Setenv("TU_PROMPT_BUILDER_MCP_CONFIG_MAX_KB", "0")
	if _, err := Load(); err == nil {
		t.Fatal("nonpositive MCP config bound accepted")
	}
}

func TestLoadTomlPromptBuilderKeys(t *testing.T) {
	dir := t.TempDir()
	body := []byte(`session.secret = "test-secret"
prompt.builder_enabled = "true"
prompt.builder_mcp_config_max_kb = "128"
`)
	if err := os.WriteFile(filepath.Join(dir, "terminu.toml"), body, 0o600); err != nil {
		t.Fatalf("write toml: %v", err)
	}
	t.Setenv("TU_DATA_DIR", dir)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.PromptBuilderEnabled || cfg.PromptBuilderMCPConfigMaxKB != 128 {
		t.Fatalf("toml prompt builder config = %v/%d", cfg.PromptBuilderEnabled, cfg.PromptBuilderMCPConfigMaxKB)
	}
}
