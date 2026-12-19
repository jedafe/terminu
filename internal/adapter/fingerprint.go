// Ref: .teos/adr/ADR-014-prompt-action-opt-in.md — prompt identity in
// detection dedup. State/kind/evidence are not enough once input bytes can
// actuate: two different menus can share all of those fields inside one
// output burst. The fingerprint is the semantic identity of the prompt —
// title, ordered labels/hints/defaults, and exact input-bearing shape —
// hashed so dedup memory stays bounded and screen text is not copied into
// yet another durable/log-adjacent string.
package adapter

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
)

type fingerprintOption struct {
	Label   string
	Hint    string
	Input   string
	Default bool
}

// SemanticFingerprint returns a bounded digest of one match's prompt
// semantics. Empty means there is no prompt identity (working states and
// prompt-free matches). Inputs are deliberately part of the identity:
// a card advertising stale actuation bytes is not a harmless display
// artifact once the operator can tap it.
func SemanticFingerprint(m *StateMatch) string {
	if m == nil || m.Prompt == nil {
		return ""
	}
	opts := make([]fingerprintOption, len(m.Prompt.Options))
	for i, o := range m.Prompt.Options {
		opts[i] = fingerprintOption{Label: o.Label, Hint: o.Hint, Input: o.Input, Default: o.Default}
	}
	// Length-prefix the two scalar fields before JSON so no future encoding
	// ambiguity can make distinct titles/kinds share a tuple boundary.
	payload, err := json.Marshal(struct {
		Kind    string
		Title   string
		Options []fingerprintOption
	}{
		Kind:    strconv.Itoa(len(string(m.Prompt.Kind))) + ":" + string(m.Prompt.Kind),
		Title:   strconv.Itoa(len(m.Prompt.Title)) + ":" + m.Prompt.Title,
		Options: opts,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}
