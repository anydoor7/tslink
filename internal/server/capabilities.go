package server

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/daemon"
	"github.com/anydoor7/tslink/internal/registry"
)

// advertisedCapabilities is what this daemon writes to runtime.json
// capabilities. A capability is added here only by the change that makes its
// enforcement complete and initialized before the first snapshot write; until
// then the CLI refuses to hand this daemon the matching registry field.
//
// callers: the caller gate on both entry paths, the limiter, connection
// tracking with deadline revocation and the clock highwater are constructed
// with the Server and loaded in Run before the first registry is applied.
// blocks and upstream_deny: block/freeze enforcement, the policy applier,
// conn_track on every entry path and guarded upstream dials are wired before
// the first snapshot.
func advertisedCapabilities() []string {
	return []string{callerpolicy.CapabilityCallers, callerpolicy.CapabilityBlocks, callerpolicy.CapabilityUpstreamDeny}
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

// unenforcedPolicyError refuses a registry carrying policy this daemon does
// not enforce. A build that reads schema 4 without enforcing a field must
// treat it like an unreadable registry, never serve as if it were absent: a
// CLI may write to a stopped daemon, and the next daemon to start can be such
// a build.
func unenforcedPolicyError(reg *registry.Registry) error {
	var missing []string
	advertised := advertisedCapabilities()
	for _, name := range registry.RequiredCapabilities(reg) {
		if !slices.Contains(advertised, name) {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("registry requires capabilities this daemon does not enforce: %s; upgrade TSLink", strings.Join(missing, ", "))
}
