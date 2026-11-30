package callerpolicy

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// ReasonNoGrant is the denial of a machine caller no rule names. It is the
// visitor code every TSLink entry path already answers for "no access".
const ReasonNoGrant = "no_grant"

// Caller is the attested identity a rule is matched against: the node's
// StableID and its tags, both from the request's fresh WhoIs.
type Caller struct {
	NodeID string
	Tags   []string
}

func (c Caller) Named(principal string) bool {
	if strings.HasPrefix(principal, NodePrefix) {
		return c.NodeID != "" && principal[len(NodePrefix):] == c.NodeID
	}
	return slices.Contains(c.Tags, principal)
}

// Request is the part of an HTTP request a rule constrains. Path is the
// escaped path that already passed CheckPath.
type Request struct {
	Method  string
	Path    string
	Upgrade bool
}

// IsMachine classifies a caller for one service. In rules mode a node that
// machine_nodes records or a rule names is a machine even when untagged, which
// overrides any owner or admin role it would otherwise have; any tagged node
// is a machine everywhere. Everyone else takes the people path.
func IsMachine(p ServicePolicy, c Caller) bool {
	if len(c.Tags) > 0 {
		return true
	}
	if c.NodeID == "" || p.Mode != CallerModeRules {
		return false
	}
	node := NodePrefix + c.NodeID
	if slices.Contains(p.MachineNodes, node) {
		return true
	}
	for _, rule := range p.Callers {
		if rule.Principal == node {
			return true
		}
	}
	return false
}

// Names reports whether any rule, expired or not, names the caller.
func Names(rules []Rule, c Caller) bool {
	for _, rule := range rules {
		if c.Named(rule.Principal) {
			return true
		}
	}
	return false
}

// Limits are the per-node bounds a request is admitted under. A zero Rate
// means no rate limit.
type Limits struct {
	Rate          Rate
	Burst         int
	MaxConcurrent int
}

// Verdict is the outcome of Evaluate.
type Verdict struct {
	// Rule is the index of the one rule that admitted the request, or -1.
	Rule int
	// Reason is empty when admitted, else the denial reason.
	Reason string
	// Limits are the strictest bounds of every unexpired rule naming the
	// caller, whichever rule admitted it, so switching rules cannot widen a
	// quota.
	Limits Limits
	// Latch reports a rule naming the caller whose deadline has passed but
	// whose durable expired latch is not yet written.
	Latch bool
}

// RuleOrdinal is the 1-based ordinal of rule index i as reported in
// X-TSLink-Caller-Rule, access events and `callers list`. It is stable while
// the rule list is unchanged; editing the list renumbers later rules.
func RuleOrdinal(i int) string { return strconv.Itoa(i + 1) }

// Rule match stages, in evaluation order; a rule that fails later got closer.
const (
	stageMethod = iota
	stageUpgrade
	stagePath
	stageMatched
)

var stageReasons = [...]string{stageMethod: ReasonMethodNotAllowed, stageUpgrade: ReasonUpgradeNotAllowed, stagePath: ReasonPathNotAllowed}

// Evaluate decides a machine caller's request against a service's rules at
// now (already raised to the clock highwater). A request passes only when a
// single unexpired rule matches principal, method, upgrade and path together;
// rules are never combined. A denial names the stage the closest rule failed,
// or caller_rule_expired when every rule naming the caller has expired.
func Evaluate(rules []Rule, c Caller, req Request, now time.Time) Verdict {
	v := Verdict{Rule: -1}
	named, live, best := 0, 0, -1
	for i, rule := range rules {
		if !c.Named(rule.Principal) {
			continue
		}
		named++
		if rule.ExpiredAt(now) {
			v.Latch = v.Latch || !rule.Expired
			continue
		}
		live++
		v.Limits = stricter(v.Limits, rule)
		stage := ruleStage(rule, req)
		if stage == stageMatched {
			if v.Rule < 0 {
				v.Rule = i
			}
			continue
		}
		best = max(best, stage)
	}
	if v.Limits.MaxConcurrent == 0 {
		v.Limits.MaxConcurrent = DefaultMaxConcurrent
	}
	switch {
	case v.Rule >= 0:
	case named == 0:
		v.Reason = ReasonNoGrant
	case live == 0:
		v.Reason = ReasonCallerRuleExpired
	default:
		v.Reason = stageReasons[best]
	}
	return v
}

func ruleStage(rule Rule, req Request) int {
	if !(len(rule.Methods) == 1 && rule.Methods[0] == AllMethods) && !slices.Contains(rule.Methods, req.Method) {
		return stageMethod
	}
	if req.Upgrade && !rule.Upgrade {
		return stageUpgrade
	}
	if len(rule.PathPrefixes) == 0 {
		return stageMatched
	}
	for _, prefix := range rule.PathPrefixes {
		if PrefixMatches(prefix, req.Path) {
			return stageMatched
		}
	}
	return stagePath
}

// stricter folds one rule's declared bounds into l. An undeclared bound never
// relaxes a declared one.
func stricter(l Limits, rule Rule) Limits {
	if rule.Rate != "" {
		rate, err := ParseRate(rule.Rate)
		if err == nil {
			burst := rule.Burst
			if burst == 0 {
				burst = rate.Count
			}
			if l.Rate.Count == 0 || rate.perSecond() < l.Rate.perSecond() {
				l.Rate = rate
			}
			if l.Burst == 0 || burst < l.Burst {
				l.Burst = burst
			}
		}
	}
	if rule.MaxConcurrent > 0 && (l.MaxConcurrent == 0 || rule.MaxConcurrent < l.MaxConcurrent) {
		l.MaxConcurrent = rule.MaxConcurrent
	}
	return l
}

func (r Rate) perSecond() float64 {
	if r.Count == 0 || r.Per <= 0 {
		return 0
	}
	return float64(r.Count) / r.Per.Seconds()
}

// NextDeadline returns the earliest deadline after now among rules that have
// not latched, or nil. The daemon arms its expiry timer with it.
func NextDeadline(rules []Rule, now time.Time) *time.Time {
	var next *time.Time
	for _, rule := range rules {
		if rule.Expired {
			continue
		}
		deadline, err := rule.Deadline()
		if err != nil || deadline == nil || !deadline.After(now) {
			continue
		}
		if next == nil || deadline.Before(*next) {
			d := *deadline
			next = &d
		}
	}
	return next
}
