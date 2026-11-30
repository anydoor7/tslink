package server

import (
	"log/slog"

	"github.com/anydoor7/tslink/internal/daemon"
)

// advertisedCapabilities is what this daemon writes to runtime.json
// capabilities. A capability is added here only by the change that makes its
// enforcement complete and initialized before the first snapshot write; until
// then the CLI refuses to hand this daemon the matching registry field.
func advertisedCapabilities() []string {
	return nil
}

// currentDaemonInstanceID never blocks startup: without it the CLI cannot
// verify this daemon's runtime claims and refuses policy writes, which is the
// fail-closed outcome.
func currentDaemonInstanceID() string {
	id, err := daemon.CurrentInstanceID()
	if err != nil {
		slog.Warn("daemon instance identity unavailable; policy writes will be refused until restart", "error", err)
		return ""
	}
	return id
}
