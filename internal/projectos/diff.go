package projectos

import (
	"fmt"
	"strings"
)

// UnifiedDiff produces a conservative single-hunk unified diff. It is not a
// minimal Myers diff; it is exact display evidence. The hunk spans the first
// through last changed line plus context, so separated edits remain inside
// one truthful hunk rather than being silently reordered.
//
// Lines compare with their terminators: a change limited to the final
// newline is a real byte change and renders the conventional
// "\ No newline at end of file" marker instead of an empty or context-only
// hunk that would hide the change from the reviewing operator.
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
	aLine, bLine := aStart+1, bStart+1
	if aCount == 0 {
		aLine = aStart
	}
	if bCount == 0 {
		bLine = bStart
	}
	fmt.Fprintf(&out, "--- a/%s\n+++ b/%s\n@@ -%d,%d +%d,%d @@\n", rel, rel, aLine, aCount, bLine, bCount)
	for i := aStart; i < prefix && i < len(a); i++ {
		emitDiffLine(&out, ' ', a[i])
	}
	for i := prefix; i < aEnd && i < len(a); i++ {
		emitDiffLine(&out, '-', a[i])
	}
	for i := prefix; i < bEnd && i < len(b); i++ {
		emitDiffLine(&out, '+', b[i])
	}
	for i := aEnd; i < aStop && i < len(a); i++ {
		emitDiffLine(&out, ' ', a[i])
	}
	return out.String()
}

func emitDiffLine(out *strings.Builder, prefix byte, line string) {
	out.WriteByte(prefix)
	if strings.HasSuffix(line, "\n") {
		out.WriteString(line)
		return
	}
	out.WriteString(line)
	out.WriteString("\n\\ No newline at end of file\n")
}

// splitLines splits after every newline so each element keeps its own
// terminator; a final unterminated line compares unequal to the same text
// with a trailing newline, which is exactly the byte truth being reviewed.
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := []string{}
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines = append(lines, s[start:i+1])
			start = i + 1
		}
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}
