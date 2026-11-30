package registry

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
)

// CodeAckWidenRequired refuses a caller-policy change that widens access
// without the owner's explicit acknowledgement.
const CodeAckWidenRequired = "ack_widen_required"

// CallersChange is the committed outcome of a caller-policy mutation.
type CallersChange struct {
	Service Service
	Changed bool
	// Migrated lists legacy allowed_users tag entries converted into explicit
	// full-access rules; Dropped lists the ones removed because the new rules
	// already name that tag.
	Migrated []string
	Dropped  []string
	// ModeChanged reports entering or leaving rules mode, which restarts the
	// app's node; rule edits within rules mode restart nothing.
	ModeChanged bool
}

// mutateCallers runs one caller-policy change of app in a registry
// transaction. authorize runs inside it with the current state.
func mutateCallers(ctx context.Context, path, app string, authorize func(*Registry, Service) error, change func(*Service, *CallersChange) error) (CallersChange, error) {
	var out CallersChange
	err := withLockContext(mutationContext(ctx), path, func() error {
		reg, err := loadForMutation(path)
		if err != nil {
			return err
		}
		for i := range reg.Services {
			if reg.Services[i].Name != app {
				continue
			}
			if authorize != nil {
				if err := authorize(reg, reg.Services[i]); err != nil {
					return err
				}
			}
			before := policyContent(&Registry{Services: reg.Services[i : i+1]})
			svc := reg.Services[i]
			if err := change(&svc, &out); err != nil {
				return err
			}
			out.Service = svc
			if string(before) == string(policyContent(&Registry{Services: []Service{svc}})) && slices.Equal(svc.AllowedUsers, reg.Services[i].AllowedUsers) {
				return nil
			}
			if err := ValidateService(svc); err != nil {
				return err
			}
			out.ModeChanged = svc.CallerMode != reg.Services[i].CallerMode
			reg.Services[i] = svc
			out.Changed = true
			return save(path, reg)
		}
		return CodedError{Code: "not_found", Message: "service not found: " + app, Next: []string{"tslink list"}}
	})
	return out, err
}

func callerRuleError(err error) error {
	return CodedError{Code: CodeInvalidCallerRule, Message: err.Error(), Next: []string{"tslink callers set --help"}}
}

// SetCallersContext replaces app's caller rules with rules (at least one).
func SetCallersContext(ctx context.Context, path, app string, rules []callerpolicy.Rule, migrateLegacy bool, now time.Time, authorize func(*Registry, Service) error) (CallersChange, error) {
	return EditCallersContext(ctx, path, app, func([]callerpolicy.Rule) []callerpolicy.Rule { return slices.Clone(rules) }, migrateLegacy, now, authorize)
}

// EditCallersContext sets app's caller rules to edit(current) in one
// transaction; the result needs at least one rule. It enters rules mode,
// records every node principal in machine_nodes (which only grows), and
// anchors a relative lifetime ("for") without issued_at at now. Expired
// latches in the result are kept. A service with legacy allowed_users tag
// entries is refused unless migrateLegacy converts each into an explicit
// full-access rule; a tag the new rules already name is dropped instead,
// never widened.
func EditCallersContext(ctx context.Context, path, app string, edit func([]callerpolicy.Rule) []callerpolicy.Rule, migrateLegacy bool, now time.Time, authorize func(*Registry, Service) error) (CallersChange, error) {
	return mutateCallers(ctx, path, app, authorize, func(svc *Service, out *CallersChange) error {
		if svc.Type == TypeTCP {
			return CodedError{Code: CodeInvalidCallerRule, Message: "caller rules apply to HTTP proxy and file services; tcp services cannot enforce methods or paths"}
		}
		rules := edit(slices.Clone(svc.Callers))
		if len(rules) == 0 {
			return CodedError{Code: CodeInvalidCallerRule, Message: "caller rules need at least one rule; use callers clear to remove them", Next: []string{"tslink callers clear " + svc.Name}}
		}
		for i := range rules {
			if rules[i].For != "" && rules[i].IssuedAt == nil {
				issued := now.UTC()
				rules[i].IssuedAt = &issued
			}
		}
		if err := callerpolicy.ValidateRules(rules); err != nil {
			return callerRuleError(err)
		}
		if callerpolicy.HasLegacyTagEntry(svc.AllowedUsers) {
			if !migrateLegacy {
				return CodedError{Code: CodeCallerRulesLegacyTagConflict, Message: fmt.Sprintf("%s allows machines through legacy allowed_users tag entries, which cannot coexist with caller rules", svc.Name), Next: []string{"tslink callers set " + svc.Name + " --migrate-legacy ...", "tslink access explain " + svc.Name}}
			}
			var people []string
			for _, entry := range svc.AllowedUsers {
				switch {
				case !strings.HasPrefix(entry, callerpolicy.TagPrefix):
					people = append(people, entry)
				case slices.ContainsFunc(rules, func(r callerpolicy.Rule) bool { return r.Principal == entry }):
					out.Dropped = append(out.Dropped, entry)
				default:
					out.Migrated = append(out.Migrated, entry)
					rules = append(rules, callerpolicy.Rule{Principal: entry, Methods: []string{callerpolicy.AllMethods}, AllMethodsAck: true, Upgrade: true, Note: "migrated from allowed_users"})
				}
			}
			if len(people) == 0 && !svc.PeopleScoped {
				// An empty legacy list admits every tailnet person: removing
				// the last tag entry would open the app to people it refused.
				return CodedError{Code: CodeCallerRulesLegacyTagConflict, Message: fmt.Sprintf("%s's allowed_users holds only tag entries; migrating them would open the app to every tailnet person", svc.Name), Next: []string{"tslink add " + svc.Name + " --allow <login> (keep a person entry), then retry --migrate-legacy"}}
			}
			if err := callerpolicy.ValidateRules(rules); err != nil {
				return callerRuleError(err)
			}
			svc.AllowedUsers = people
		}
		svc.Callers = rules
		svc.CallerMode = callerpolicy.CallerModeRules
		for _, node := range callerpolicy.NodePrincipals(rules) {
			if !slices.Contains(svc.MachineNodes, node) {
				svc.MachineNodes = append(svc.MachineNodes, node)
			}
		}
		return nil
	})
}

// ClearCallersContext removes every caller rule of app. Rules mode and
// machine_nodes stay: machine callers are refused until new rules name them.
func ClearCallersContext(ctx context.Context, path, app string, authorize func(*Registry, Service) error) (CallersChange, error) {
	return mutateCallers(ctx, path, app, authorize, func(svc *Service, _ *CallersChange) error {
		svc.Callers = nil
		return nil
	})
}

// LeaveRulesModeContext returns app to legacy access, forgetting its machine
// nodes. It widens access, so it needs ackWiden and a service without rules.
func LeaveRulesModeContext(ctx context.Context, path, app string, ackWiden bool, authorize func(*Registry, Service) error) (CallersChange, error) {
	if !ackWiden {
		return CallersChange{}, CodedError{Code: CodeAckWidenRequired, Message: "returning to legacy access gives machine nodes back their owner or admin role; pass --ack-widen", Next: []string{"tslink callers mode " + app + " legacy --ack-widen"}}
	}
	return mutateCallers(ctx, path, app, authorize, func(svc *Service, _ *CallersChange) error {
		if len(svc.Callers) > 0 {
			return CodedError{Code: "conflict", Message: fmt.Sprintf("%s still has caller rules; clear them first", svc.Name), Next: []string{"tslink callers clear " + svc.Name}}
		}
		svc.CallerMode, svc.MachineNodes = "", nil
		return nil
	})
}

// ForgetMachineNodeContext removes node from app's machine_nodes, returning
// that node to the people path. It widens access, so it needs ackWiden and no
// rule may still name the node.
func ForgetMachineNodeContext(ctx context.Context, path, app, node string, ackWiden bool, authorize func(*Registry, Service) error) (CallersChange, error) {
	if err := callerpolicy.ValidateNodePrincipal(node); err != nil {
		return CallersChange{}, callerRuleError(err)
	}
	if !ackWiden {
		return CallersChange{}, CodedError{Code: CodeAckWidenRequired, Message: "forgetting a machine node gives it back its owner or admin role; pass --ack-widen", Next: []string{"tslink callers forget-node " + app + " " + node + " --ack-widen"}}
	}
	return mutateCallers(ctx, path, app, authorize, func(svc *Service, _ *CallersChange) error {
		if slices.ContainsFunc(svc.Callers, func(r callerpolicy.Rule) bool { return r.Principal == node }) {
			return CodedError{Code: "conflict", Message: fmt.Sprintf("a caller rule of %s still names %s", svc.Name, node), Next: []string{"tslink callers list " + svc.Name}}
		}
		if !slices.Contains(svc.MachineNodes, node) {
			return CodedError{Code: "not_found", Message: fmt.Sprintf("%s is not a machine node of %s", node, svc.Name), Next: []string{"tslink callers list " + svc.Name}}
		}
		svc.MachineNodes = slices.DeleteFunc(slices.Clone(svc.MachineNodes), func(n string) bool { return n == node })
		return nil
	})
}

// callerExpiryDue reports a rule whose deadline is at or before now and
// whose latch is not written, without changing reg (a shared snapshot).
func callerExpiryDue(reg *Registry, now time.Time) bool {
	for _, svc := range reg.Services {
		for _, rule := range svc.Callers {
			if !rule.Expired && rule.ExpiredAt(now) {
				return true
			}
		}
	}
	return false
}

// latchCallerExpiry sets the durable expired latch of every rule whose
// deadline is at or before now.
func latchCallerExpiry(reg *Registry, now time.Time) bool {
	changed := false
	for i := range reg.Services {
		for j := range reg.Services[i].Callers {
			rule := &reg.Services[i].Callers[j]
			if !rule.Expired && rule.ExpiredAt(now) {
				rule.Expired = true
				changed = true
			}
		}
	}
	return changed
}

// TryExpireCallerRules writes the expired latch of every caller rule whose
// deadline has passed at now. It never waits behind another writer: a busy
// lock is registry_unavailable, and the gate that needed the latch refuses
// the request. No lock is taken when nothing needs latching.
func TryExpireCallerRules(path string, now time.Time) (bool, error) {
	shared, _, err := SharedPortalPreflight(path)
	if err != nil {
		return false, err
	}
	if !callerExpiryDue(shared, now) {
		return false, nil
	}
	changed := false
	acquired, err := tryWithLock(path, func() error {
		reg, err := loadForMutation(path)
		if err != nil {
			return err
		}
		if changed = latchCallerExpiry(reg, now); changed {
			return save(path, reg)
		}
		return nil
	})
	if err == nil && !acquired {
		err = CodedError{Code: "registry_unavailable", Message: "registry writer busy"}
	}
	return changed, err
}
