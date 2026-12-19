// Ref: .teos/sections/06 — Pin() declares verified version coverage;
// a probed binary version outside the constraint degrades the badge to
// "unverified" (the adapter still runs — spec §9 fallback contract).
package adapter

import (
	"regexp"
	"strconv"
	"strings"
)

// Pin status values — the adapter_pins table + /api/adapters surface.
const (
	PinVerified   = "verified"
	PinUnverified = "unverified"
	PinUnknown    = "unknown" // no binary version observed yet
)

// Satisfies reports whether version (e.g. "1.2.3") falls inside a pin
// constraint like ">=1.0 <2.0". An unparseable version is honest:
// it fails the constraint rather than guessing.
func Satisfies(constraint, version string) bool {
	v, ok := parseVersion(version)
	if !ok {
		return false
	}
	for _, term := range strings.Fields(constraint) {
		op, want := splitOp(term)
		w, ok := parseVersion(want)
		if !ok {
			continue // a bad constraint term can't gate anything
		}
		cmp := compareVersion(v, w)
		switch op {
		case ">=":
			if cmp < 0 {
				return false
			}
		case "<=":
			if cmp > 0 {
				return false
			}
		case ">":
			if cmp <= 0 {
				return false
			}
		case "<":
			if cmp >= 0 {
				return false
			}
		case "", "=", "==":
			// A bare term ("1.5") is an exact match — it must constrain,
			// not slip through as "any version satisfies".
			if cmp != 0 {
				return false
			}
		case "!=":
			if cmp == 0 {
				return false
			}
		default:
			// An operator we don't parse (~>, ^, …) can't weaken the
			// constraint — fail closed rather than verify by accident.
			return false
		}
	}
	return true
}

// PinStatus evaluates a seen version against the constraint — the badge
// state for a bound adapter.
func PinStatus(constraint, seenVersion string) string {
	if seenVersion == "" {
		return PinUnknown
	}
	if Satisfies(constraint, seenVersion) {
		return PinVerified
	}
	return PinUnverified
}

// parseVersion reads X[.Y[.Z]] — a leading v and suffixes (-beta.1) are
// tolerated; components are numeric only.
func parseVersion(s string) ([3]int, bool) {
	var v [3]int
	s = strings.TrimSpace(strings.TrimPrefix(s, "v"))
	if i := strings.IndexAny(s, "-+ "); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

func compareVersion(a, b [3]int) int {
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] - b[i]
		}
	}
	return 0
}

// splitOp separates a leading comparison operator from its version.
func splitOp(term string) (op, ver string) {
	for i, r := range term {
		if r >= '0' && r <= '9' {
			return term[:i], term[i:]
		}
	}
	return "", term
}

// defaultVersionTokenRe reads the first X.Y(.Z) token — the tool-agnostic
// extraction shape, correct for clean outputs like "devin 3000.16.0" or
// "1.0.5 (Claude Code)" but noise-sensitive: a output shaped like "built
// with go1.24.2 — tool 3.1.0" extracts the toolchain's version instead
// of the tool's, and the dangerous direction is a noise token satisfying
// the constraint while the real version would not.
var defaultVersionTokenRe = regexp.MustCompile(`\d+\.\d+(?:\.\d+)?`)

// ExtractVersion pulls the version token from one --version output. The
// adapter-declared pattern is authoritative when present: its first
// capture group (or the full match when no group exists) is the version,
// and no-match or an uncompilable pattern fails closed with empty —
// never a fallback to noise-sensitive extraction, because the pattern
// exists exactly to reject the noise. Empty pattern means the default
// first-token shape.
func ExtractVersion(output, pattern string) string {
	if pattern == "" {
		return defaultVersionTokenRe.FindString(output)
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "" // a broken declaration is no measurement at all
	}
	m := re.FindStringSubmatch(output)
	if m == nil {
		return ""
	}
	if len(m) > 1 {
		return m[1]
	}
	return m[0]
}
