// Ref: .teos/adr/ADR-009-prompt-action-input-path.md —
// developer proof runner for exact prompt-input bytes. This is a local
// verification tool, not a session runtime execution path.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jedafe/terminu/internal/inputproof"
)

func main() {
	var scenarioName, scenarioFile, binary, outPath, castPath string
	var timeout time.Duration
	flag.StringVar(&scenarioName, "scenario", "", "built-in scenario name ("+strings.Join(inputproof.BuiltinNames(), ", ")+")")
	flag.StringVar(&scenarioFile, "file", "", "JSON scenario file (overrides -scenario)")
	flag.StringVar(&binary, "binary", "", "pinned tool binary to execute")
	flag.StringVar(&outPath, "out", "", "write proof JSON here instead of stdout")
	flag.StringVar(&castPath, "cast", "", "write asciinema-v2 proof transcript here")
	flag.DurationVar(&timeout, "timeout", 45*time.Second, "overall proof timeout")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), `usage: tu-input-proof -scenario NAME -binary PATH [-out proof.json]

Runs a real pinned CLI under a real PTY, waits for the curated adapter to
extract the target prompt, writes the adapter's exact input bytes for one
option, and verifies the declared postcondition. A passing proof is the
only acceptable basis for setting AdapterPin.InputVerifiedAt.

Built-in scenarios: %s

`, strings.Join(inputproof.BuiltinNames(), ", "))
		flag.PrintDefaults()
	}
	flag.Parse()
	if err := run(scenarioName, scenarioFile, binary, outPath, castPath, timeout); err != nil {
		fmt.Fprintln(os.Stderr, "tu-input-proof:", err)
		os.Exit(1)
	}
}

func run(scenarioName, scenarioFile, binaryPath, outPath, castPath string, timeout time.Duration) error {
	var sc inputproof.Scenario
	if scenarioFile != "" {
		b, err := os.ReadFile(expandHome(scenarioFile))
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &sc); err != nil {
			return fmt.Errorf("parse scenario: %w", err)
		}
	} else {
		if scenarioName == "" {
			return errors.New("-scenario or -file is required")
		}
		var ok bool
		sc, ok = inputproof.Builtin(scenarioName)
		if !ok {
			return fmt.Errorf("unknown scenario %q (built-ins: %s)", scenarioName, strings.Join(inputproof.BuiltinNames(), ", "))
		}
	}
	if binaryPath == "" {
		return errors.New("-binary is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	proof, err := inputproof.Run(ctx, sc, inputproof.Options{Binary: expandHome(binaryPath), CastPath: expandHome(castPath)})
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(proof, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if outPath == "" {
		_, err = os.Stdout.Write(b)
		return err
	}
	out := expandHome(outPath)
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(out, b, 0o600); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "proof passed: %s (%s) -> %s\n", proof.Name, proof.BinaryVersion, out)
	return nil
}

func expandHome(path string) string {
	if path == "~" {
		home, _ := os.UserHomeDir()
		return home
	}
	if strings.HasPrefix(path, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, path[2:])
	}
	return path
}
