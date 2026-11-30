package config

import "testing"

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
