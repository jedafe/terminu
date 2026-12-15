// Ref: .teos/sections/15-remote-node-daemon.md — artifact distribution.
// The trusted-digest hierarchy is exactly: the central release manifest
// embedded at build time, a previously verified cached artifact of that
// exact version, or explicit operator provisioning in the distribution
// directory. A development build carries an empty manifest and cannot
// invent one — assisted download is then unavailable unless the operator
// seeds the directory. Write access to the directory is the operator-
// provisioned trust root: ownership/mode drift is distribution-
// unavailable evidence, never silent trust.
package nodedist

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

// ProtoRange mirrors the wire shape — contiguous integer support.
type ProtoRange struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

// Artifact is one node binary's trusted metadata.
type Artifact struct {
	Name            string     `json:"name"`
	Release         string     `json:"release"`
	GOOS            string     `json:"goos"`
	GOARCH          string     `json:"goarch"`
	Bytes           int64      `json:"bytes"`
	SHA256          string     `json:"sha256"`
	ControlProtocol ProtoRange `json:"control_protocol"`
	HostProtocol    ProtoRange `json:"host_protocol"`
}

// Manifest is the release metadata — exactly what the release pipeline
// embeds and what an operator seeds per release directory.
type Manifest struct {
	Release   string     `json:"release"`
	Artifacts []Artifact `json:"artifacts"`
}

//go:embed embedded/manifest.json
var embeddedManifest []byte

// Embedded parses the build-time manifest — empty release means a
// development build with no trusted artifact metadata.
func Embedded() (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(embeddedManifest, &m); err != nil {
		return nil, fmt.Errorf("embedded manifest malformed: %w", err)
	}
	return &m, nil
}

// ArtifactNames are the spec-fixed distribution artifact identities.
var ArtifactNames = []string{"terminu-node-linux-amd64", "terminu-node-linux-arm64"}
