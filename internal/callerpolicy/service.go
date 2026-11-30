package callerpolicy

import (
	"errors"
	"fmt"
	"strings"
)

// ErrLegacyTagConflict refuses legacy allowed_users tag entries on a service
// in caller-rules mode.
var ErrLegacyTagConflict = errors.New(ReasonCallerRulesLegacyTagConflict)

// ServicePolicy is the caller-policy state of one service.
type ServicePolicy struct {
	Callers      []Rule
	Mode         string
	MachineNodes []string
	// LegacyTagEntries reports tag: entries in the service's allowed_users.
	LegacyTagEntries bool
}

// Validate checks the persistent enforcement invariants: rules imply rules
// mode; machine nodes imply rules mode; every node principal a rule names is
// recorded in machine_nodes; and rules mode excludes legacy tag entries, even
// after its last rule is gone.
func (p ServicePolicy) Validate() error {
	if err := ValidateRules(p.Callers); err != nil {
		return err
	}
	switch p.Mode {
	case "", CallerModeRules:
	default:
		return fmt.Errorf("caller_mode must be %q or absent", CallerModeRules)
	}
	if len(p.Callers) > 0 && p.Mode != CallerModeRules {
		return fmt.Errorf("caller rules require caller_mode %q", CallerModeRules)
	}
	if len(p.MachineNodes) > 0 && p.Mode != CallerModeRules {
		return fmt.Errorf("machine_nodes require caller_mode %q", CallerModeRules)
	}
	if len(p.MachineNodes) > MaxMachineNodes {
		return fmt.Errorf("at most %d machine_nodes are allowed", MaxMachineNodes)
	}
	recorded := make(map[string]bool, len(p.MachineNodes))
	for _, node := range p.MachineNodes {
		if err := ValidateNodePrincipal(node); err != nil {
			return fmt.Errorf("machine_nodes: %w", err)
		}
		if recorded[node] {
			return fmt.Errorf("duplicate machine node %q", node)
		}
		recorded[node] = true
	}
	for _, node := range NodePrincipals(p.Callers) {
		if !recorded[node] {
			return fmt.Errorf("caller rule principal %s is missing from machine_nodes", node)
		}
	}
	if p.Mode == CallerModeRules && p.LegacyTagEntries {
		return fmt.Errorf("%w: legacy allowed_users tag entries cannot coexist with caller rules mode", ErrLegacyTagConflict)
	}
	return nil
}

// HasLegacyTagEntry reports a tag: entry in an allowed_users list.
func HasLegacyTagEntry(allowedUsers []string) bool {
	for _, entry := range allowedUsers {
		if strings.HasPrefix(entry, TagPrefix) {
			return true
		}
	}
	return false
}
