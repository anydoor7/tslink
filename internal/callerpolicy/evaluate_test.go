package callerpolicy

import (
	"testing"
	"time"
)

func TestEvaluateNegativeMatrix(t *testing.T) {
	past := t2030.Add(-time.Hour)
	future := t2030.Add(time.Hour)
	review := Rule{Principal: "tag:agent-review", Methods: []string{"GET", "HEAD"}, PathPrefixes: []string{"/api/", "/artifacts"}}
	writer := Rule{Principal: "tag:agent-write", Methods: []string{"POST"}, PathPrefixes: []string{"/api/jobs/"}}
	admin := Rule{Principal: "tag:agent-admin", Methods: []string{"GET"}, PathPrefixes: []string{"/admin/"}}
	ws := Rule{Principal: "tag:agent-ws", Methods: []string{"GET"}, Upgrade: true, PathPrefixes: []string{"/ws"}}
	node := Rule{Principal: "node:nOWNER1", Methods: []string{"GET"}, PathPrefixes: []string{"/status"}}
	expired := Rule{Principal: "tag:agent-old", Methods: []string{"GET"}, ExpiresAt: &past}
	latched := Rule{Principal: "tag:agent-old", Methods: []string{"GET"}, ExpiresAt: &future, Expired: true}
	live := Rule{Principal: "tag:agent-mixed", Methods: []string{"GET"}, ExpiresAt: &future}
	dead := Rule{Principal: "tag:agent-mixed", Methods: []string{"POST"}, ExpiresAt: &past}
	star := Rule{Principal: "tag:agent-all", Methods: []string{"*"}, AllMethodsAck: true}
	rules := []Rule{review, writer, admin, ws, node, expired, latched, live, dead, star}

	tagged := func(tags ...string) Caller { return Caller{NodeID: "nX", Tags: tags} }
	cases := []struct {
		name   string
		caller Caller
		req    Request
		rule   int
		reason string
		latch  bool
	}{
		{"read allowed", tagged("tag:agent-review"), Request{"GET", "/api/x", false}, 0, "", false},
		{"bare prefix itself", tagged("tag:agent-review"), Request{"HEAD", "/artifacts", false}, 0, "", false},
		{"segment boundary", tagged("tag:agent-review"), Request{"GET", "/artifactsx", false}, -1, ReasonPathNotAllowed, false},
		{"method denied", tagged("tag:agent-review"), Request{"POST", "/api/x", false}, -1, ReasonMethodNotAllowed, false},
		{"path denied", tagged("tag:agent-review"), Request{"GET", "/admin/", false}, -1, ReasonPathNotAllowed, false},
		{"upgrade denied by default", tagged("tag:agent-review"), Request{"GET", "/api/ws", true}, -1, ReasonUpgradeNotAllowed, false},
		{"upgrade allowed", tagged("tag:agent-ws"), Request{"GET", "/ws", true}, 3, "", false},
		{"unnamed tag", tagged("tag:other"), Request{"GET", "/api/x", false}, -1, ReasonNoGrant, false},
		{"untagged unnamed node", Caller{NodeID: "nY"}, Request{"GET", "/api/x", false}, -1, ReasonNoGrant, false},
		// Rule A's method with rule B's path never combine: write on review's
		// path and read on writer's path are both refused for a node holding
		// both tags.
		{"cross rule write", tagged("tag:agent-review", "tag:agent-write"), Request{"POST", "/api/x", false}, -1, ReasonPathNotAllowed, false},
		{"cross rule admin", tagged("tag:agent-write", "tag:agent-admin"), Request{"POST", "/admin/x", false}, -1, ReasonPathNotAllowed, false},
		{"multi tag own rule", tagged("tag:agent-review", "tag:agent-write"), Request{"POST", "/api/jobs/1", false}, 1, "", false},
		{"node principal", Caller{NodeID: "nOWNER1"}, Request{"GET", "/status", false}, 4, "", false},
		{"node principal path", Caller{NodeID: "nOWNER1"}, Request{"GET", "/api/x", false}, -1, ReasonPathNotAllowed, false},
		{"all rules expired", tagged("tag:agent-old"), Request{"GET", "/", false}, -1, ReasonCallerRuleExpired, true},
		{"partly expired ignores dead", tagged("tag:agent-mixed"), Request{"POST", "/", false}, -1, ReasonMethodNotAllowed, true},
		{"partly expired keeps live", tagged("tag:agent-mixed"), Request{"GET", "/", false}, 7, "", true},
		{"star method", tagged("tag:agent-all"), Request{"PATCH", "/anything", false}, 9, "", false},
		{"star no upgrade", tagged("tag:agent-all"), Request{"GET", "/anything", true}, -1, ReasonUpgradeNotAllowed, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Evaluate(rules, tc.caller, tc.req, t2030)
			if v.Rule != tc.rule || v.Reason != tc.reason || v.Latch != tc.latch {
				t.Fatalf("Evaluate = rule %d reason %q latch %v, want rule %d reason %q latch %v", v.Rule, v.Reason, v.Latch, tc.rule, tc.reason, tc.latch)
			}
		})
	}
}

func TestEvaluateLatchedRuleStaysExpiredWhenClockMovesBack(t *testing.T) {
	deadline := t2030
	rule := Rule{Principal: "tag:a", Methods: []string{"GET"}, ExpiresAt: &deadline, Expired: true}
	v := Evaluate([]Rule{rule}, Caller{Tags: []string{"tag:a"}}, Request{Method: "GET", Path: "/"}, t2030.Add(-24*time.Hour))
	if v.Reason != ReasonCallerRuleExpired || v.Latch {
		t.Fatalf("latched rule revived by an earlier clock: %+v", v)
	}
}

func TestEvaluateStrictestLimitsAcrossNamingRules(t *testing.T) {
	rules := []Rule{
		{Principal: "tag:a", Methods: []string{"GET"}, Rate: "100/s", Burst: 200, MaxConcurrent: 16},
		{Principal: "tag:b", Methods: []string{"POST"}, Rate: "5/s", MaxConcurrent: 4},
		{Principal: "tag:c", Methods: []string{"GET"}, Rate: "1/s", MaxConcurrent: 1},
	}
	// The GET is admitted by tag:a's rule, but tag:b's bounds still apply:
	// the key is the node, not the rule.
	v := Evaluate(rules, Caller{Tags: []string{"tag:a", "tag:b"}}, Request{Method: "GET", Path: "/"}, t2030)
	if v.Rule != 0 {
		t.Fatalf("rule = %d", v.Rule)
	}
	want := Limits{Rate: Rate{Count: 5, Per: time.Second}, Burst: 5, MaxConcurrent: 4}
	if v.Limits != want {
		t.Fatalf("limits = %+v, want %+v", v.Limits, want)
	}
	v = Evaluate(rules[:1], Caller{Tags: []string{"tag:a"}}, Request{Method: "GET", Path: "/"}, t2030)
	if v.Limits.MaxConcurrent != 16 || v.Limits.Burst != 200 {
		t.Fatalf("single rule limits = %+v", v.Limits)
	}
	v = Evaluate([]Rule{{Principal: "tag:a", Methods: []string{"GET"}}}, Caller{Tags: []string{"tag:a"}}, Request{Method: "GET", Path: "/"}, t2030)
	if v.Limits != (Limits{MaxConcurrent: DefaultMaxConcurrent}) {
		t.Fatalf("undeclared limits = %+v, want only the default concurrency", v.Limits)
	}
}

func TestIsMachine(t *testing.T) {
	rules := ServicePolicy{Mode: CallerModeRules, MachineNodes: []string{"node:nKEPT"}, Callers: []Rule{{Principal: "node:nRULE", Methods: []string{"GET"}}}}
	cases := []struct {
		name   string
		policy ServicePolicy
		caller Caller
		want   bool
	}{
		{"tagged legacy", ServicePolicy{}, Caller{NodeID: "n1", Tags: []string{"tag:a"}}, true},
		{"untagged legacy", ServicePolicy{}, Caller{NodeID: "nRULE"}, false},
		{"node named by rule overrides owner", rules, Caller{NodeID: "nRULE"}, true},
		{"node kept after rules cleared", ServicePolicy{Mode: CallerModeRules, MachineNodes: []string{"node:nKEPT"}}, Caller{NodeID: "nKEPT"}, true},
		{"other untagged node is a person", rules, Caller{NodeID: "nPERSON"}, false},
		{"empty node id", rules, Caller{}, false},
	}
	for _, tc := range cases {
		if got := IsMachine(tc.policy, tc.caller); got != tc.want {
			t.Errorf("%s: IsMachine = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestNextDeadline(t *testing.T) {
	a, b, past := t2030.Add(2*time.Hour), t2030.Add(time.Hour), t2030.Add(-time.Hour)
	issued := t2030
	rules := []Rule{
		{Principal: "tag:a", Methods: []string{"GET"}, ExpiresAt: &a},
		{Principal: "tag:a", Methods: []string{"GET"}, ExpiresAt: &past},
		{Principal: "tag:a", Methods: []string{"GET"}, ExpiresAt: &b, Expired: true},
		{Principal: "tag:a", Methods: []string{"GET"}, For: "90m", IssuedAt: &issued},
		{Principal: "tag:a", Methods: []string{"GET"}},
	}
	got := NextDeadline(rules, t2030)
	if want := t2030.Add(90 * time.Minute); got == nil || !got.Equal(want) {
		t.Fatalf("NextDeadline = %v, want %v", got, want)
	}
	if NextDeadline(rules[4:], t2030) != nil {
		t.Fatal("rule without deadline produced one")
	}
}

func TestLimiterConcurrencyBeforeRate(t *testing.T) {
	l := NewLimiter()
	limits := Limits{Rate: Rate{Count: 2, Per: time.Second}, Burst: 2, MaxConcurrent: 1}
	a, reason, _ := l.Acquire("app", "n1", limits, t2030)
	if a == nil || reason != "" {
		t.Fatalf("first acquire refused: %s", reason)
	}
	if _, reason, _ := l.Acquire("app", "n1", limits, t2030); reason != ReasonConcurrencyLimited {
		t.Fatalf("second concurrent acquire = %q", reason)
	}
	a.Release()
	a.Release() // idempotent
	if got := l.Active("app", "n1"); got != 0 {
		t.Fatalf("active after double release = %d", got)
	}
	b, _, _ := l.Acquire("app", "n1", limits, t2030)
	b.Release()
	_, reason, wait := l.Acquire("app", "n1", limits, t2030)
	if reason != ReasonRateLimited || wait < time.Second {
		t.Fatalf("third acquire within a second = %q wait %v", reason, wait)
	}
	if got := l.Active("app", "n1"); got != 0 {
		t.Fatalf("a rate refusal held a concurrency slot: %d", got)
	}
	c, reason, _ := l.Acquire("app", "n1", limits, t2030.Add(600*time.Millisecond))
	if c == nil {
		t.Fatalf("refill did not admit: %s", reason)
	}
	// Another node and another service have their own keys.
	if a, reason, _ := l.Acquire("app", "n2", limits, t2030); a == nil {
		t.Fatalf("other node refused: %s", reason)
	}
	if a, reason, _ := l.Acquire("other", "n1", limits, t2030); a == nil {
		t.Fatalf("other service refused: %s", reason)
	}
}

func TestLimiterFullTableRefusesNewKeysAndEvictsOnlyIdleFull(t *testing.T) {
	l := NewLimiter()
	limits := Limits{Rate: Rate{Count: 1, Per: time.Hour}, Burst: 1, MaxConcurrent: 4}
	held := make([]*Admission, 0, LimiterTableCapacity)
	for i := range LimiterTableCapacity {
		a, reason, _ := l.Acquire("app", nodeName(i), limits, t2030)
		if a == nil {
			t.Fatalf("key %d refused: %s", i, reason)
		}
		held = append(held, a)
	}
	if _, reason, _ := l.Acquire("app", "new", limits, t2030); reason != ReasonLimiterTableFull {
		t.Fatalf("new key on a full table = %q", reason)
	}
	// Released but with an empty bucket: forgetting it would hand back a
	// token, so it is not evictable yet.
	held[7].Release()
	if _, reason, _ := l.Acquire("app", "new", limits, t2030); reason != ReasonLimiterTableFull {
		t.Fatalf("evicted a key whose bucket was not full: %q", reason)
	}
	if a, reason, _ := l.Acquire("app", "new", limits, t2030.Add(2*time.Hour)); a == nil {
		t.Fatalf("idle full key not evicted: %s", reason)
	}
	if l.Keys("app") != LimiterTableCapacity {
		t.Fatalf("keys = %d", l.Keys("app"))
	}
	if _, reason, _ := l.Acquire("app", nodeName(8), limits, t2030.Add(2*time.Hour)); reason != ReasonConcurrencyLimited && reason != "" {
		t.Fatalf("an active key lost its state: %q", reason)
	}
}

func TestLimiterRateAddedToKnownKeyStartsFull(t *testing.T) {
	l := NewLimiter()
	a, _, _ := l.Acquire("app", "n1", Limits{MaxConcurrent: 4}, t2030)
	a.Release()
	if a, reason, _ := l.Acquire("app", "n1", Limits{Rate: Rate{Count: 1, Per: time.Minute}, Burst: 1, MaxConcurrent: 4}, t2030); a == nil {
		t.Fatalf("first rated request refused: %s", reason)
	}
}

func nodeName(i int) string { return "n" + RuleOrdinal(i) }
