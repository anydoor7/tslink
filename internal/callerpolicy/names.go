package callerpolicy

import "slices"

// Denial reasons recorded in access events and returned in JSON envelopes.
// They are defined once here and shared by the caller gate, the kill switch,
// route leases and the access-log sanitizer.
const (
	ReasonMethodNotAllowed             = "method_not_allowed"
	ReasonPathNotAllowed               = "path_not_allowed"
	ReasonPathNoncanonical             = "path_noncanonical"
	ReasonUpgradeNotAllowed            = "upgrade_not_allowed"
	ReasonRateLimited                  = "rate_limited"
	ReasonConcurrencyLimited           = "concurrency_limited"
	ReasonLimiterTableFull             = "limiter_table_full"
	ReasonIsolated                     = "isolated"
	ReasonFrozen                       = "frozen"
	ReasonCallerRuleExpired            = "caller_rule_expired"
	ReasonCallerRulesLegacyTagConflict = "caller_rules_legacy_tag_conflict"
	ReasonLeaseExpired                 = "lease_expired"
	ReasonLeaseInvalid                 = "lease_invalid"
)

// EventKindControl is the access-event kind of block, unblock and policy
// mode changes.
const EventKindControl = "control"

var reasons = []string{
	ReasonMethodNotAllowed,
	ReasonPathNotAllowed,
	ReasonPathNoncanonical,
	ReasonUpgradeNotAllowed,
	ReasonRateLimited,
	ReasonConcurrencyLimited,
	ReasonLimiterTableFull,
	ReasonIsolated,
	ReasonFrozen,
	ReasonCallerRuleExpired,
	ReasonCallerRulesLegacyTagConflict,
	ReasonLeaseExpired,
	ReasonLeaseInvalid,
}

// Reasons returns every denial reason, for sanitizer allowlists.
func Reasons() []string { return slices.Clone(reasons) }

// Daemon capabilities. A daemon lists one in runtime.json only after the
// enforcement behind it is fully initialized; the CLI refuses to write the
// matching registry field to a running daemon that does not list it.
const (
	CapabilityCallers      = "callers"
	CapabilityBlocks       = "blocks"
	CapabilityPools        = "pools"
	CapabilityUpstreamDeny = "upstream_deny"
)

var capabilities = []string{CapabilityCallers, CapabilityBlocks, CapabilityPools, CapabilityUpstreamDeny}

// Capabilities returns every capability name the protocol defines.
func Capabilities() []string { return slices.Clone(capabilities) }

// KnownCapability reports whether name is a defined capability.
func KnownCapability(name string) bool { return slices.Contains(capabilities, name) }

// CallerMode values. The empty mode is legacy access.
const CallerModeRules = "rules"
