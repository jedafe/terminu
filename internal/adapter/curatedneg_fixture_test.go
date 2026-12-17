package adapter

import (
	"testing"
)

// Curated adapters must apply the same interactivity-evidence discipline
// as the generic tier: numbered output in the tool's own dialect is
// output, never a prompt — the incident shapes per family.
func TestCuratedAdapterNegativeCorpus(t *testing.T) {
	cases := []struct {
		path string
		ad   Adapter
	}{
		{"fixtures/claude/1.0neg/plan.cast", Claude()},
		{"fixtures/gemini/0.1neg/enumeration.cast", Gemini()},
	}
	for _, c := range cases {
		s := replay(t, c.path)
		if m := c.ad.Detect(s, ctx()); m != nil {
			t.Errorf("%s: informational numbered output matched: %s", c.path, m.Evidence)
		}
	}
}
