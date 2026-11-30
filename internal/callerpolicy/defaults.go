package callerpolicy

import "time"

// Defaults and bounds for caller rules, blocks, route pools and the policy
// applier. This file is the single source of these numbers: contracts and
// docs point here instead of repeating them, and every validator and runtime
// component reads the constants below.
const (
	// DefaultMaxConcurrent is the per-node concurrency ceiling for a service
	// with caller rules when no matching rule declares max_concurrent.
	DefaultMaxConcurrent = 32
	// MaxMaxConcurrent bounds a declared max_concurrent.
	MaxMaxConcurrent = 4096

	// LimiterTableCapacity bounds the in-memory limiter keys of one service or
	// pool. A full table refuses new keys (limiter_table_full).
	LimiterTableCapacity = 4096

	// ApplyConfirmWait is how long a CLI write waits for the daemon to publish
	// policy_applied_revision before it reports block_pending_apply.
	ApplyConfirmWait = 5 * time.Second
	// ConnCloseWait is how long the policy applier waits for revoked
	// connections to unregister before it publishes policy_close_pending.
	ConnCloseWait = 2 * time.Second

	// MaxLeaseTTL bounds a route pool's max_ttl and default_ttl.
	MaxLeaseTTL = 7 * 24 * time.Hour

	MaxNoteRunes   = 120
	MaxReasonRunes = 200
	MaxActorBytes  = 256

	MaxRulesPerService     = 64
	MaxMethodsPerRule      = 16
	MaxPathPrefixesPerRule = 32
	MaxPathPrefixBytes     = 1024
	MaxRateCount           = 100000
	MaxBurst               = 100000
	MaxMachineNodes        = 1024

	MaxBlocks            = 1024
	MaxBlockScopeEntries = 256
	MaxPools             = 32
	MaxPoolPorts         = 1024
	MaxPoolTargets       = 32
	MaxPoolLessees       = 64
	MaxUpstreamDenyPorts = 256
)
