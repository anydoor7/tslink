package callerpolicy

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/anydoor7/tslink/internal/duration"
)

// Rule is one caller rule. A request from a machine caller is allowed only
// when a single unexpired rule matches its principal, method, upgrade and
// path together; rules are never combined.
type Rule struct {
	Principal     string   `json:"principal"`
	Methods       []string `json:"methods"`
	AllMethodsAck bool     `json:"all_methods_ack,omitempty"`
	PathPrefixes  []string `json:"path_prefixes,omitempty"`
	Upgrade       bool     `json:"upgrade,omitempty"`
	Rate          string   `json:"rate,omitempty"`
	Burst         int      `json:"burst,omitempty"`
	MaxConcurrent int      `json:"max_concurrent,omitempty"`
	// For is anchored to IssuedAt; ExpiresAt is an absolute deadline. At most
	// one form is set; neither means the rule does not expire by time.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	For       string     `json:"for,omitempty"`
	IssuedAt  *time.Time `json:"issued_at,omitempty"`
	// Expired is a durable latch: once written, a clock moved backwards
	// cannot revive the rule.
	Expired bool   `json:"expired,omitempty"`
	Note    string `json:"note,omitempty"`
}

// AllMethods is the wildcard method; it requires AllMethodsAck.
const AllMethods = "*"

var methodPattern = regexp.MustCompile(`^[A-Z]{1,16}$`)

// Validate checks one rule in isolation. It never reads the clock.
func (r Rule) Validate() error {
	if err := ValidatePrincipal(r.Principal); err != nil {
		return err
	}
	if err := validateMethods(r.Methods, r.AllMethodsAck); err != nil {
		return err
	}
	if len(r.PathPrefixes) > MaxPathPrefixesPerRule {
		return fmt.Errorf("a caller rule allows at most %d path prefixes", MaxPathPrefixesPerRule)
	}
	seen := make(map[string]bool, len(r.PathPrefixes))
	for _, prefix := range r.PathPrefixes {
		if err := ValidatePathPrefix(prefix); err != nil {
			return fmt.Errorf("path prefix %q: %w", prefix, err)
		}
		if seen[prefix] {
			return fmt.Errorf("duplicate path prefix %q", prefix)
		}
		seen[prefix] = true
	}
	if r.Rate != "" {
		if _, err := ParseRate(r.Rate); err != nil {
			return err
		}
	}
	if r.Burst < 0 || r.Burst > MaxBurst {
		return fmt.Errorf("burst must be between 0 and %d", MaxBurst)
	}
	if r.Burst > 0 && r.Rate == "" {
		return errors.New("burst requires rate")
	}
	if r.MaxConcurrent < 0 || r.MaxConcurrent > MaxMaxConcurrent {
		return fmt.Errorf("max_concurrent must be between 0 and %d", MaxMaxConcurrent)
	}
	if _, err := r.Deadline(); err != nil {
		return err
	}
	return ValidateText("note", r.Note, MaxNoteRunes, false)
}

func validateMethods(methods []string, allAck bool) error {
	if len(methods) == 0 {
		return errors.New("a caller rule needs at least one method")
	}
	if len(methods) > MaxMethodsPerRule {
		return fmt.Errorf("a caller rule allows at most %d methods", MaxMethodsPerRule)
	}
	seen := make(map[string]bool, len(methods))
	for _, m := range methods {
		switch {
		case m == AllMethods:
			if len(methods) != 1 {
				return errors.New(`method "*" must be the only method`)
			}
			if !allAck {
				return errors.New(`method "*" requires all_methods_ack`)
			}
		case !methodPattern.MatchString(m):
			return fmt.Errorf("invalid method %q: use an uppercase HTTP method", m)
		case m == "CONNECT":
			return errors.New("CONNECT is refused on every path and cannot be allowed")
		}
		if seen[m] {
			return fmt.Errorf("duplicate method %q", m)
		}
		seen[m] = true
	}
	if allAck && methods[0] != AllMethods {
		return errors.New(`all_methods_ack is only valid with method "*"`)
	}
	return nil
}

// Deadline resolves the rule's expiry. nil means no time-based expiry.
func (r Rule) Deadline() (*time.Time, error) {
	if r.For != "" {
		if r.IssuedAt == nil || r.IssuedAt.IsZero() || r.ExpiresAt != nil {
			return nil, errors.New("caller rule for requires issued_at and excludes expires_at")
		}
		d, err := duration.ParseRelative(r.For)
		if err != nil || d <= 0 {
			return nil, errors.New("caller rule for must be a positive duration")
		}
		t := r.IssuedAt.Add(d).UTC()
		return &t, nil
	}
	if r.IssuedAt != nil {
		return nil, errors.New("caller rule issued_at requires for")
	}
	if r.ExpiresAt != nil && r.ExpiresAt.IsZero() {
		return nil, errors.New("invalid caller rule expires_at")
	}
	return r.ExpiresAt, nil
}

// ExpiredAt reports whether the latch is set or the deadline has passed.
func (r Rule) ExpiredAt(now time.Time) bool {
	if r.Expired {
		return true
	}
	deadline, err := r.Deadline()
	if err != nil {
		return true
	}
	return deadline != nil && !now.Before(*deadline)
}

// Rate is a token-bucket refill: Count tokens per Per.
type Rate struct {
	Count int
	Per   time.Duration
}

// ParseRate reads "<count>/s", "<count>/m" or "<count>/h".
func ParseRate(value string) (Rate, error) {
	count, unit, ok := strings.Cut(value, "/")
	per := map[string]time.Duration{"s": time.Second, "m": time.Minute, "h": time.Hour}[unit]
	n, err := strconv.Atoi(count)
	if !ok || per == 0 || err != nil || n < 1 || n > MaxRateCount || strconv.Itoa(n) != count {
		return Rate{}, fmt.Errorf("invalid rate %q: want <count>/s, /m or /h with count 1-%d", value, MaxRateCount)
	}
	return Rate{Count: n, Per: per}, nil
}

// ValidateRules checks a rule list: each rule and the list bound.
func ValidateRules(rules []Rule) error {
	if len(rules) > MaxRulesPerService {
		return fmt.Errorf("at most %d caller rules are allowed", MaxRulesPerService)
	}
	for i, rule := range rules {
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("caller rule %d: %w", i, err)
		}
	}
	return nil
}

// NodePrincipals returns the node: principals of rules, in order, once each.
func NodePrincipals(rules []Rule) []string {
	var out []string
	seen := map[string]bool{}
	for _, rule := range rules {
		if strings.HasPrefix(rule.Principal, NodePrefix) && !seen[rule.Principal] {
			seen[rule.Principal] = true
			out = append(out, rule.Principal)
		}
	}
	return out
}
