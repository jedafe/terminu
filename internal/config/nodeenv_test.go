package config

import (
	"os"
	"testing"
)

func TestNodeKnobStrictValidation(t *testing.T) {
	os.Setenv("TU_SESSION_SECRET", "test-secret")
	defer os.Unsetenv("TU_SESSION_SECRET")
	for _, kv := range [][2]string{
		{"TU_NODE_ENROLL_TTL_S", "-5"},
		{"TU_NODE_OUTPUT_CREDIT_KB", "0"},
		{"TU_NODE_INPUT_WINDOW_FRAMES", "abc"},
	} {
		os.Setenv(kv[0], kv[1])
		if _, err := Load(); err == nil {
			os.Unsetenv(kv[0])
			t.Fatalf("%s=%s accepted", kv[0], kv[1])
		}
		os.Unsetenv(kv[0])
	}
	// TTL ceiling discipline
	os.Setenv("TU_NODE_ENROLL_TTL_S", "99999")
	os.Setenv("TU_NODE_ENROLL_MAX_TTL_S", "100")
	if _, err := Load(); err == nil {
		t.Fatal("ttl above ceiling accepted")
	}
	os.Unsetenv("TU_NODE_ENROLL_TTL_S")
	os.Unsetenv("TU_NODE_ENROLL_MAX_TTL_S")

	c, err := Load()
	if err != nil {
		t.Fatalf("clean load: %v", err)
	}
	if c.NodeEnrollTTLSec != 900 || c.NodeOutputCreditKB != 256 || c.NodeInputWindowFrames != 64 {
		t.Fatalf("defaults wrong: %d %d %d", c.NodeEnrollTTLSec, c.NodeOutputCreditKB, c.NodeInputWindowFrames)
	}
	os.Setenv("TU_NODE_ENROLL_ATTEMPTS_PER_MIN", "25")
	c, err = Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c.NodeEnrollAttemptsPerMin != 25 {
		t.Fatalf("override not applied: %d", c.NodeEnrollAttemptsPerMin)
	}
	os.Unsetenv("TU_NODE_ENROLL_ATTEMPTS_PER_MIN")
}
