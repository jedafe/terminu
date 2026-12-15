package main

import (
	"strings"
	"testing"
)

// The bundle never rides the command line — positional or unknown-flag
// forms fail before any network or state mutation (§15: process tables
// and shell history are visible).
func TestEnrollFlagRejection(t *testing.T) {
	for _, args := range [][]string{
		{"terminu-enroll-v1.positional-bundle-text"},
		{"--unknown-flag"},
		{"--bundle-file"}, // missing path
		{"--bundle-file", "/tmp/x", "--bundle-stdin"},
		{}, // neither source
	} {
		if err := runEnroll(args); err == nil {
			t.Fatalf("args %v must fail before any exchange", args)
		}
	}
}

func TestEnrollRejectsPositionalWithSecurityReasoning(t *testing.T) {
	err := runEnroll([]string{"some-positional-text"})
	if err == nil {
		t.Fatal("positional must reject")
	}
	if !strings.Contains(err.Error(), "command line") {
		t.Fatalf("rejection should name the process-table visibility reason: %v", err)
	}
}
