package callerpolicy

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

var t2030 = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

func validRule() Rule {
	return Rule{Principal: "tag:agent-review", Methods: []string{"GET", "HEAD"}, PathPrefixes: []string{"/api/"}}
}

func TestRuleValidateTable(t *testing.T) {
	ts := t2030
	cases := []struct {
		name   string
		mutate func(*Rule)
		ok     bool
	}{
		{"minimal", func(*Rule) {}, true},
		{"node principal", func(r *Rule) { r.Principal = "node:n1234CNTRL" }, true},
		{"all methods acked", func(r *Rule) { r.Methods = []string{"*"}; r.AllMethodsAck = true }, true},
		{"rate burst concurrency", func(r *Rule) { r.Rate = "20/s"; r.Burst = 40; r.MaxConcurrent = 8 }, true},
		{"expires_at", func(r *Rule) { r.ExpiresAt = &ts }, true},
		{"for anchored", func(r *Rule) { r.For = "4h"; r.IssuedAt = &ts }, true},
		{"no path prefixes", func(r *Rule) { r.PathPrefixes = nil }, true},
		{"note 120 runes", func(r *Rule) { r.Note = strings.Repeat("界", MaxNoteRunes) }, true},
		{"login principal", func(r *Rule) { r.Principal = "alice@example.com" }, false},
		{"bad tag", func(r *Rule) { r.Principal = "tag:Agent" }, false},
		{"bad node", func(r *Rule) { r.Principal = "node:" }, false},
		{"no methods", func(r *Rule) { r.Methods = nil }, false},
		{"star without ack", func(r *Rule) { r.Methods = []string{"*"} }, false},
		{"star with others", func(r *Rule) { r.Methods = []string{"*", "GET"}; r.AllMethodsAck = true }, false},
		{"ack without star", func(r *Rule) { r.AllMethodsAck = true }, false},
		{"lowercase method", func(r *Rule) { r.Methods = []string{"get"} }, false},
		{"connect", func(r *Rule) { r.Methods = []string{"CONNECT"} }, false},
		{"duplicate method", func(r *Rule) { r.Methods = []string{"GET", "GET"} }, false},
		{"relative prefix", func(r *Rule) { r.PathPrefixes = []string{"api/"} }, false},
		{"noncanonical prefix", func(r *Rule) { r.PathPrefixes = []string{"/api/%2e%2e/"} }, false},
		{"duplicate prefix", func(r *Rule) { r.PathPrefixes = []string{"/a", "/a"} }, false},
		{"bad rate", func(r *Rule) { r.Rate = "20/d" }, false},
		{"burst without rate", func(r *Rule) { r.Burst = 4 }, false},
		{"negative concurrency", func(r *Rule) { r.MaxConcurrent = -1 }, false},
		{"huge concurrency", func(r *Rule) { r.MaxConcurrent = MaxMaxConcurrent + 1 }, false},
		{"for without issued_at", func(r *Rule) { r.For = "4h" }, false},
		{"issued_at without for", func(r *Rule) { r.IssuedAt = &ts }, false},
		{"both expiry forms", func(r *Rule) { r.For = "4h"; r.IssuedAt = &ts; r.ExpiresAt = &ts }, false},
		{"zero expires_at", func(r *Rule) { zero := time.Time{}; r.ExpiresAt = &zero }, false},
		{"note too long", func(r *Rule) { r.Note = strings.Repeat("a", MaxNoteRunes+1) }, false},
		{"note control", func(r *Rule) { r.Note = "a\nb" }, false},
		{"note bidi separator", func(r *Rule) { r.Note = "a\u2028b" }, false},
		{"note bidi override", func(r *Rule) { r.Note = "a\u202Eb" }, false},
	}
	for _, c := range cases {
		r := validRule()
		c.mutate(&r)
		err := r.Validate()
		if (err == nil) != c.ok {
			t.Errorf("%s: Validate() = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestParseRate(t *testing.T) {
	good := map[string]Rate{"1/s": {1, time.Second}, "20/m": {20, time.Minute}, "100000/h": {100000, time.Hour}}
	for in, want := range good {
		got, err := ParseRate(in)
		if err != nil || got != want {
			t.Errorf("ParseRate(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "0/s", "-1/s", "01/s", "1/", "/s", "1/d", "1.5/s", "100001/s", "1/s/s", " 1/s"} {
		if _, err := ParseRate(in); err == nil {
			t.Errorf("ParseRate(%q) = nil error, want refusal", in)
		}
	}
}

func TestRuleExpiry(t *testing.T) {
	issued := t2030
	r := validRule()
	r.For = "1h"
	r.IssuedAt = &issued
	if r.ExpiredAt(t2030.Add(59 * time.Minute)) {
		t.Fatal("rule expired before its deadline")
	}
	if !r.ExpiredAt(t2030.Add(time.Hour)) {
		t.Fatal("rule not expired at its deadline")
	}
	r.Expired = true
	if !r.ExpiredAt(t2030) {
		t.Fatal("the expired latch did not hold when the clock reads earlier")
	}
	if validRule().ExpiredAt(t2030.Add(1000 * time.Hour)) {
		t.Fatal("a rule without expiry expired")
	}
	broken := validRule()
	broken.For = "1h"
	if !broken.ExpiredAt(t2030) {
		t.Fatal("an unresolvable deadline must read as expired")
	}
}

func TestServicePolicyPersistentMode(t *testing.T) {
	node := Rule{Principal: "node:nAAAA", Methods: []string{"GET"}}
	tag := Rule{Principal: "tag:agent", Methods: []string{"GET"}}
	cases := []struct {
		name string
		p    ServicePolicy
		ok   bool
		is   error
	}{
		{"none", ServicePolicy{}, true, nil},
		{"tag rule", ServicePolicy{Callers: []Rule{tag}, Mode: CallerModeRules}, true, nil},
		{"node rule recorded", ServicePolicy{Callers: []Rule{node}, Mode: CallerModeRules, MachineNodes: []string{"node:nAAAA"}}, true, nil},
		{"cleared rules keep mode", ServicePolicy{Mode: CallerModeRules}, true, nil},
		{"cleared rules keep machine nodes", ServicePolicy{Mode: CallerModeRules, MachineNodes: []string{"node:nAAAA"}}, true, nil},
		{"rules without mode", ServicePolicy{Callers: []Rule{tag}}, false, nil},
		{"machine nodes without mode", ServicePolicy{MachineNodes: []string{"node:nAAAA"}}, false, nil},
		{"node rule unrecorded", ServicePolicy{Callers: []Rule{node}, Mode: CallerModeRules}, false, nil},
		{"unknown mode", ServicePolicy{Mode: "legacy"}, false, nil},
		{"duplicate machine node", ServicePolicy{Mode: CallerModeRules, MachineNodes: []string{"node:nA", "node:nA"}}, false, nil},
		{"tag in machine nodes", ServicePolicy{Mode: CallerModeRules, MachineNodes: []string{"tag:x"}}, false, nil},
		{"legacy tag with rules", ServicePolicy{Callers: []Rule{tag}, Mode: CallerModeRules, LegacyTagEntries: true}, false, ErrLegacyTagConflict},
		{"legacy tag after clear", ServicePolicy{Mode: CallerModeRules, LegacyTagEntries: true}, false, ErrLegacyTagConflict},
		{"legacy tag in legacy mode", ServicePolicy{LegacyTagEntries: true}, true, nil},
	}
	for _, c := range cases {
		err := c.p.Validate()
		if (err == nil) != c.ok {
			t.Errorf("%s: Validate() = %v, want ok=%v", c.name, err, c.ok)
		}
		if c.is != nil && !errors.Is(err, c.is) {
			t.Errorf("%s: error %v is not %v", c.name, err, c.is)
		}
	}
}

func TestValidateRulesBound(t *testing.T) {
	rules := make([]Rule, MaxRulesPerService+1)
	for i := range rules {
		rules[i] = validRule()
	}
	if ValidateRules(rules[:MaxRulesPerService]) != nil {
		t.Fatal("the maximum rule count was refused")
	}
	if ValidateRules(rules) == nil {
		t.Fatal("one rule over the bound was accepted")
	}
}

func TestNamesAreTheDesignedSet(t *testing.T) {
	want := []string{"method_not_allowed", "path_not_allowed", "path_noncanonical", "upgrade_not_allowed", "rate_limited", "concurrency_limited", "limiter_table_full", "isolated", "frozen", "caller_rule_expired", "caller_rules_legacy_tag_conflict", "lease_expired", "lease_invalid"}
	if got := Reasons(); !slices.Equal(got, want) {
		t.Fatalf("Reasons() = %v, want %v", got, want)
	}
	got := Reasons()
	got[0] = "mutated"
	if Reasons()[0] != want[0] {
		t.Fatal("Reasons() exposes its backing array")
	}
	if caps := Capabilities(); !slices.Equal(caps, []string{"callers", "blocks", "pools", "upstream_deny"}) {
		t.Fatalf("Capabilities() = %v", caps)
	}
	if KnownCapability("metrics") || !KnownCapability("blocks") {
		t.Fatal("KnownCapability disagrees with Capabilities")
	}
}
