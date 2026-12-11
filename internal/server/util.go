package server

import (
	"strconv"
	"time"
)

// Version reports the running build — overridden at build time via
// -ldflags "-X github.com/jedafe/terminu/internal/server.Version=vX.Y.Z".
// Unstamped local compiles honestly report dev rather than a stale release.
var Version = "dev"

func parseID(s string) (int64, error) {
	return strconv.ParseInt(s, 10, 64)
}

func parseT(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}
