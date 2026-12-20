package projectos

import (
	"fmt"
	"strings"
)

func managedStart(rel string) string {
	return "<!-- project-os:managed " + rel + " -->"
}

const managedEnd = "<!-- /project-os:managed -->"

func managedBlock(rel, body string) string {
	body = strings.TrimRight(body, "\n")
	return managedStart(rel) + "\n" + body + "\n" + managedEnd + "\n"
}

// MergeManagedBlock replaces the existing same-path managed block or appends
// one after untouched existing content. Malformed/multiple same-path blocks
// are conflicts because guessing which region owns the truth would risk
// destroying brownfield canon.
func mergeManagedBlock(existing []byte, rel, desiredBlock string) (string, error) {
	startMarker := managedStart(rel)
	text := string(existing)
	firstStart := strings.Index(text, startMarker)
	if firstStart < 0 {
		if text == "" {
			return desiredBlock, nil
		}
		// Byte-for-byte preservation: existing content is never trimmed or
		// re-terminated. The append inserts only separator bytes — enough
		// newlines to end the final existing line plus one blank line —
		// before the opening marker.
		sep := "\n\n"
		if strings.HasSuffix(text, "\n\n") {
			sep = ""
		} else if strings.HasSuffix(text, "\n") {
			sep = "\n"
		}
		return text + sep + desiredBlock, nil
	}
	if strings.Index(text[firstStart+len(startMarker):], startMarker) >= 0 {
		return "", fmt.Errorf("multiple managed blocks for %s", rel)
	}
	endRel := strings.Index(text[firstStart:], managedEnd)
	if endRel < 0 {
		return "", fmt.Errorf("unterminated managed block for %s", rel)
	}
	endStart := firstStart + endRel
	endAfter := endStart + len(managedEnd)
	return text[:firstStart] + strings.TrimRight(desiredBlock, "\n") + text[endAfter:], nil
}
