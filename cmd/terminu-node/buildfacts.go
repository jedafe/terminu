package main

import (
	"encoding/json"
	"fmt"
	"runtime"

	"github.com/jedafe/terminu/internal/node/buildinfo"
	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// runBuildFacts prints the exact binary's self-reported distribution
// metadata — the release pipeline hashes the artifact and uses this for
// the digest manifest, so the protocol ranges are the binary's own truth
// rather than a copied constant that can drift.
func runBuildFacts() {
	facts := map[string]any{
		"version": buildinfo.Version,
		"goos":    runtime.GOOS,
		"goarch":  runtime.GOARCH,
		"control_protocol": map[string]int{
			"min": ncontrol.ProtoMin, "max": ncontrol.ProtoMax,
		},
		"host_protocol": map[string]int{
			"min": hcontrol.ProtoMin, "max": hcontrol.ProtoMax,
		},
	}
	buf, err := json.Marshal(facts)
	if err != nil {
		panic(err)
	}
	fmt.Println(string(buf))
}
