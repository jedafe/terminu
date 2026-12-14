package nodecfg

import "testing"

func TestDefaultsLoad(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatalf("defaults must load: %v", err)
	}
	if c.SessionBufferKB != 512 || c.ExitTombstoneMax != 100 || c.ReconnectInitialMS != 1000 {
		t.Fatalf("defaults drifted from catalog: %+v", c)
	}
}

func TestMalformedFailsLoad(t *testing.T) {
	for _, v := range []string{"0", "-3", "abc", "1.5"} {
		t.Setenv("TU_NODE_SESSION_BUFFER_KB", v)
		if _, err := Load(); err == nil {
			t.Fatalf("value %q must fail config load", v)
		}
	}
	t.Setenv("TU_NODE_SESSION_BUFFER_KB", "256")
	c, err := Load()
	if err != nil || c.SessionBufferKB != 256 {
		t.Fatalf("valid override = %v, %v", c.SessionBufferKB, err)
	}
}

func TestStateDirOverride(t *testing.T) {
	t.Setenv("TU_NODE_STATE_DIR", "/tmp/custom-state")
	c, err := Load()
	if err != nil || c.StateDir != "/tmp/custom-state" {
		t.Fatalf("state dir = %q, %v", c.StateDir, err)
	}
}
