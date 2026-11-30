package registry

import (
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
)

const (
	BlockKindIsolate = "isolate"
	BlockKindFreeze  = "freeze"
)

// Block is a persistent kill-switch entry. isolate names a machine principal;
// freeze names none and stops every caller in its scope.
type Block struct {
	ID        string     `json:"id"`
	Kind      string     `json:"kind"`
	Principal string     `json:"principal,omitempty"`
	Scope     BlockScope `json:"scope"`
	Reason    string     `json:"reason"`
	By        string     `json:"by"`
	// Revision is the policy_revision of the write that created the block.
	Revision  uint64     `json:"revision"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// Expired is a durable latch; a clock moved backwards cannot revive it.
	Expired bool `json:"expired,omitempty"`
}

// BlockScope is either all, or a set of apps and pools.
type BlockScope struct {
	Apps  []string `json:"apps,omitempty"`
	Pools []string `json:"pools,omitempty"`
	All   bool     `json:"all,omitempty"`
}

var blockIDPattern = regexp.MustCompile(`^b_[0-9A-HJKMNP-TV-Z]{26}$`)

func blockError(format string, args ...any) error {
	return CodedError{Code: CodeInvalidPolicy, Message: fmt.Sprintf(format, args...)}
}

// validateBlocks checks blocks in isolation from services: a scope may name an
// app or pool that does not exist (yet), and then applies when it appears.
func validateBlocks(blocks []Block, policy *Policy) error {
	if len(blocks) > callerpolicy.MaxBlocks {
		return blockError("at most %d blocks are allowed", callerpolicy.MaxBlocks)
	}
	ids := make(map[string]bool, len(blocks))
	for _, b := range blocks {
		if !blockIDPattern.MatchString(b.ID) {
			return blockError("block id %q must be b_ followed by a ULID", b.ID)
		}
		if ids[b.ID] {
			return blockError("duplicate block id %q", b.ID)
		}
		ids[b.ID] = true
		switch b.Kind {
		case BlockKindIsolate:
			if err := callerpolicy.ValidatePrincipal(b.Principal); err != nil {
				return blockError("block %s: %v", b.ID, err)
			}
		case BlockKindFreeze:
			if b.Principal != "" {
				return blockError("block %s: freeze names no principal", b.ID)
			}
		default:
			return blockError("block %s: kind must be isolate or freeze", b.ID)
		}
		if err := validateBlockScope(b.Scope); err != nil {
			return blockError("block %s: %v", b.ID, err)
		}
		if err := callerpolicy.ValidateText("reason", b.Reason, callerpolicy.MaxReasonRunes, true); err != nil {
			return blockError("block %s: %v", b.ID, err)
		}
		if err := callerpolicy.ValidateText("by", b.By, callerpolicy.MaxActorBytes, true); err != nil || len(b.By) > callerpolicy.MaxActorBytes {
			return blockError("block %s: by must name the actor in at most %d bytes without control characters", b.ID, callerpolicy.MaxActorBytes)
		}
		if b.CreatedAt.IsZero() {
			return blockError("block %s: created_at is required", b.ID)
		}
		if b.ExpiresAt != nil && !b.ExpiresAt.After(b.CreatedAt) {
			return blockError("block %s: expires_at must be after created_at", b.ID)
		}
		if b.Revision == 0 || policy == nil || b.Revision > policy.PolicyRevision {
			return blockError("block %s: revision must be positive and not exceed policy.policy_revision", b.ID)
		}
	}
	return nil
}

func validateBlockScope(s BlockScope) error {
	if s.All {
		if len(s.Apps) > 0 || len(s.Pools) > 0 {
			return fmt.Errorf("scope all excludes apps and pools")
		}
		return nil
	}
	if len(s.Apps) == 0 && len(s.Pools) == 0 {
		return fmt.Errorf("scope needs all, apps or pools")
	}
	if len(s.Apps)+len(s.Pools) > callerpolicy.MaxBlockScopeEntries {
		return fmt.Errorf("scope names at most %d apps and pools", callerpolicy.MaxBlockScopeEntries)
	}
	for _, list := range [][]string{s.Apps, s.Pools} {
		seen := map[string]bool{}
		for _, name := range list {
			if !nameRegexp.MatchString(name) || len(name) > 63 || seen[name] {
				return fmt.Errorf("scope name %q is invalid or repeated", name)
			}
			seen[name] = true
		}
	}
	return nil
}

// Active reports whether b is in force at now, the daemon's clock highwater.
func (b Block) Active(now time.Time) bool {
	return !b.Expired && (b.ExpiresAt == nil || now.Before(*b.ExpiresAt))
}

// Covers reports whether b's scope includes app.
func (b Block) Covers(app string) bool {
	return b.Scope.All || slices.Contains(b.Scope.Apps, app)
}

// BlockDecision is what the blocks in force say about one caller of an app.
type BlockDecision struct {
	// Reason is callerpolicy.ReasonFrozen or ReasonIsolated, or "" to admit.
	Reason string
	// Block is the id of the deciding block.
	Block string
	// NeedIdentity is set when an isolate covers the app and the caller's
	// identity is unknown: the caller is admitted only once a fresh WhoIs
	// shows no isolate names it.
	NeedIdentity bool
}

// DecideBlocks applies the blocks in force at now to a caller of app. caller
// is nil when no WhoIs was made; public marks a Funnel visitor, who has no
// tailnet identity and so is never isolated, only frozen.
func DecideBlocks(blocks []Block, app string, caller *callerpolicy.Caller, public bool, now time.Time) BlockDecision {
	var d BlockDecision
	for _, b := range blocks {
		if !b.Covers(app) || !b.Active(now) {
			continue
		}
		switch {
		case b.Kind == BlockKindFreeze:
			return BlockDecision{Reason: callerpolicy.ReasonFrozen, Block: b.ID}
		case public:
		case caller == nil:
			d.NeedIdentity = true
		case d.Reason == "" && caller.Named(b.Principal):
			d.Reason, d.Block = callerpolicy.ReasonIsolated, b.ID
		}
	}
	if d.Reason != "" {
		d.NeedIdentity = false
	}
	return d
}
