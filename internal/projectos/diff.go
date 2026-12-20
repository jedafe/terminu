package projectos

import (
	"fmt"
	"strings"
)

// UnifiedDiff produces a conservative single-hunk unified diff. It is not a
// minimal Myers diff; it is exact display evidence. The hunk spans the first
// through last changed line plus context, so separated edits remain inside
// one truthful hunk rather than being silently reordered.
func UnifiedDiff(rel string, before, after []byte) string {
	if string(before) == string(after) {
		return ""
	}
	a := splitLines(string(before))
	b := splitLines(string(after))
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix && a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}
	aEnd := len(a) - suffix
	bEnd := len(b) - suffix
	ctx := 3
	aStart := max(0, prefix-ctx)
	bStart := max(0, prefix-ctx)
	aStop := min(len(a), aEnd+ctx)
	bStop := min(len(b), bEnd+ctx)
	aCount := aStop - aStart
	bCount := bStop - bStart
	var out strings.Builder
	fmt.Fprintf(&out, "--- a/%s\n+++ b/%s\n@@ -%d,%d +%d,%d @@\n", rel, rel, aStart+1, aCount, bStart+1, bCount)
	for i := aStart; i < prefix && i < len(a); i++ {
		fmt.Fprintf(&out, " %s\n", a[i])
	}
	for i := prefix; i < aEnd && i < len(a); i++ {
		fmt.Fprintf(&out, "-%s\n", a[i])
	}
	for i := prefix; i < bEnd && i < len(b); i++ {
		fmt.Fprintf(&out, "+%s\n", b[i])
	}
	for i := aEnd; i < aStop && i < len(a); i++ {
		fmt.Fprintf(&out, " %s\n", a[i])
	}
	return out.String()
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, "\n")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}
