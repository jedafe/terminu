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

func TestLoadSSHKnobs(t *testing.T) {
	t.Setenv("TU_SESSION_SECRET", "test-secret")
	t.Setenv("TU_DATA_DIR", t.TempDir())
	t.Setenv("TU_SSH_CONNECT_TIMEOUT_S", "20")
	t.Setenv("TU_SSH_KEEPALIVE_S", "45")
	t.Setenv("TU_SSH_PS_INTERVAL_S", "8")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SSHConnectTimeoutSec != 20 || cfg.SSHKeepaliveSec != 45 || cfg.SSHPSIntervalSec != 8 {
		t.Fatalf("ssh config = %d/%d/%d", cfg.SSHConnectTimeoutSec, cfg.SSHKeepaliveSec, cfg.SSHPSIntervalSec)
	}
	for _, tc := range []struct{ key, val string }{
		{"TU_SSH_CONNECT_TIMEOUT_S", "0"},
		{"TU_SSH_KEEPALIVE_S", "0"},
		{"TU_SSH_PS_INTERVAL_S", "0"},
	} {
		t.Setenv("TU_SSH_CONNECT_TIMEOUT_S", "10")
		t.Setenv("TU_SSH_KEEPALIVE_S", "30")
		t.Setenv("TU_SSH_PS_INTERVAL_S", "5")
		t.Setenv(tc.key, tc.val)
		if _, err := Load(); err == nil {
			t.Fatalf("%s=%s accepted, want validation error", tc.key, tc.val)
		}
	}
}

func TestLoadTomlSSHKeys(t *testing.T) {
	dir := t.TempDir()
	body := []byte(`session.secret = "test-secret"
ssh.connect_timeout_s = "15"
ssh.keepalive_s = "40"
ssh.ps_interval_s = "7"
`)
	if err := os.WriteFile(filepath.Join(dir, "terminu.toml"), body, 0o600); err != nil {
		t.Fatalf("write toml: %v", err)
	}
	t.Setenv("TU_DATA_DIR", dir)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SSHConnectTimeoutSec != 15 || cfg.SSHKeepaliveSec != 40 || cfg.SSHPSIntervalSec != 7 {
		t.Fatalf("toml ssh config = %d/%d/%d", cfg.SSHConnectTimeoutSec, cfg.SSHKeepaliveSec, cfg.SSHPSIntervalSec)
	}
}

func TestRotationPairValidation(t *testing.T) {
	// Rotate-from without a target key is nonsensical config — fail the
	// boot at validation, not deep inside store opening.
	t.Setenv("TU_SESSION_SECRET", "test-secret")
	t.Setenv("TU_DATA_DIR", t.TempDir())
	t.Setenv("TU_SECRETS_KEY", "")
	t.Setenv("TU_SECRETS_KEY_ROTATE_FROM", "some-old-key")
	if _, err := Load(); err == nil {
		t.Fatal("rotate-from without TU_SECRETS_KEY must fail validation")
	}

	t.Setenv("TU_SECRETS_KEY", "same-key")
	t.Setenv("TU_SECRETS_KEY_ROTATE_FROM", "same-key")
	if _, err := Load(); err == nil {
		t.Fatal("rotation onto the same key must fail validation")
	}

	t.Setenv("TU_SECRETS_KEY_ROTATE_FROM", "distinct-old-key")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("distinct rotation pair must load: %v", err)
	}
	if cfg.SecretsKeyRotateFrom != "distinct-old-key" {
		t.Fatalf("rotate-from = %q", cfg.SecretsKeyRotateFrom)
	}
}
