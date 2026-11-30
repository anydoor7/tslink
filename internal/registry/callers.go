package registry

import (
	"errors"
	"fmt"
	"slices"

	"github.com/anydoor7/tslink/internal/callerpolicy"
)

// AgentRegistrySchemaVersion is written while any caller-policy field is
// present: services[].callers/caller_mode/machine_nodes, blocks,
// portal.gateway.pools or policy. Binaries that predate it refuse the file.
const AgentRegistrySchemaVersion = 4

const (
	CodeInvalidCallerRule            = "invalid_caller_rule"
	CodeCallerRulesLegacyTagConflict = callerpolicy.ReasonCallerRulesLegacyTagConflict
)

func serviceHasCallerFields(svc Service) bool {
	return len(svc.Callers) > 0 || svc.CallerMode != "" || len(svc.MachineNodes) > 0
}

func validateServiceCallers(svc Service) error {
	if !serviceHasCallerFields(svc) {
		return nil
	}
	if svc.Type == TypeTCP {
		return CodedError{Code: CodeInvalidCallerRule, Message: "caller rules apply to HTTP proxy and file services; tcp services cannot enforce methods or paths"}
	}
	if svc.Funnel && !svc.GuestGate {
		return CodedError{Code: CodeInvalidCallerRule, Message: fmt.Sprintf("%s is public through Funnel without a guest gate; its node has no tailnet access check, so caller rules cannot be enforced there", svc.Name)}
	}
	err := callerpolicy.ServicePolicy{
		Callers:          svc.Callers,
		Mode:             svc.CallerMode,
		MachineNodes:     svc.MachineNodes,
		LegacyTagEntries: callerpolicy.HasLegacyTagEntry(svc.AllowedUsers),
	}.Validate()
	switch {
	case err == nil:
		return nil
	case errors.Is(err, callerpolicy.ErrLegacyTagConflict):
		return CodedError{Code: CodeCallerRulesLegacyTagConflict, Message: err.Error()}
	default:
		return CodedError{Code: CodeInvalidCallerRule, Message: err.Error()}
	}
}

// hasAgentFields reports any schema-4 field. Clearing all of them lets the
// registry fall back to the minimal older version again.
func hasAgentFields(reg *Registry) bool {
	if len(reg.Blocks) > 0 || reg.Policy != nil {
		return true
	}
	if reg.Portal != nil && reg.Portal.Gateway != nil && len(reg.Portal.Gateway.Pools) > 0 {
		return true
	}
	for _, svc := range reg.Services {
		if serviceHasCallerFields(svc) {
			return true
		}
	}
	return false
}

// RequiredCapabilities lists, in protocol order, the daemon capabilities a
// running daemon must advertise before reg may be written: a daemon without
// the enforcement behind a field must never be handed that field.
func RequiredCapabilities(reg *Registry) []string {
	if reg == nil {
		return nil
	}
	need := map[string]bool{}
	for _, svc := range reg.Services {
		if serviceHasCallerFields(svc) {
			need[callerpolicy.CapabilityCallers] = true
		}
	}
	if len(reg.Blocks) > 0 {
		need[callerpolicy.CapabilityBlocks] = true
	}
	if reg.Portal != nil && reg.Portal.Gateway != nil && len(reg.Portal.Gateway.Pools) > 0 {
		need[callerpolicy.CapabilityPools] = true
	}
	if reg.Policy != nil && len(reg.Policy.UpstreamDenyPorts) > 0 {
		need[callerpolicy.CapabilityUpstreamDeny] = true
	}
	var out []string
	for _, name := range callerpolicy.Capabilities() {
		if need[name] {
			out = append(out, name)
		}
	}
	return slices.Clip(out)
}

// requireAgentSchema refuses schema-4 fields in a file that declares an older
// schema: such a file was not written by TSLink, and reading it as if it were
// would let a hand-edited version number hide enforcement from older readers.
func requireAgentSchema(reg *Registry, issues []ServiceIssue) error {
	if reg.SchemaVersion >= AgentRegistrySchemaVersion {
		return nil
	}
	present := hasAgentFields(reg)
	for _, issue := range issues {
		present = present || serviceHasCallerFields(issue.Service)
	}
	if present {
		return CodedError{Code: CodeInvalidPolicy, Message: "registry.json holds caller-policy fields but declares schema_version below 4", Next: []string{"tslink registry check --json"}}
	}
	return nil
}

// validateAgentFieldsForWrite is the write-boundary check of every schema-4
// field, so no mutation path can persist what a reader would refuse.
func validateAgentFieldsForWrite(reg *Registry) error {
	if err := validatePolicy(reg.Policy); err != nil {
		return err
	}
	if err := validateBlocks(reg.Blocks, reg.Policy); err != nil {
		return err
	}
	for _, svc := range reg.Services {
		if err := validateServiceCallers(svc); err != nil {
			return err
		}
		if err := policyServiceError(reg.Policy, svc); err != nil {
			return err
		}
	}
	return nil
}
