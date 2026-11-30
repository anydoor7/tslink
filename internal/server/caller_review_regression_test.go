package server

// Regressions for the W2315 R1 review findings, adapted from the reviewer's
// probes: each fails when behaviour deviates from the contract sentence it
// cites.

import (
	"bufio"
	"context"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/accesslog"
	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/registry"
)

func openTestStream(t *testing.T, base string) (*bufio.Reader, func()) {
	t.Helper()
	resp, err := http.Get(base + "/events")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("stream refused: %d", resp.StatusCode)
	}
	rd := bufio.NewReader(resp.Body)
	if _, err := rd.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	return rd, func() { resp.Body.Close() }
}

// streamAlive reports whether the stream still delivers data for d.
func streamAlive(rd *bufio.Reader, d time.Duration) bool {
	ended := make(chan struct{})
	go func() {
		for {
			if _, err := rd.ReadString('\n'); err != nil {
				close(ended)
				return
			}
		}
	}()
	select {
	case <-ended:
		return false
	case <-time.After(d):
		return true
	}
}

// A: server CONTRACT: "a rule change or deadline ends the ones no longer
// admitted". A person-path stream of a node that a later node: rule names.
func TestCallerRevocationReclassifiesPersonStreamOfNodeLaterNamed(t *testing.T) {
	f := newCallerFixture(t, nil, sseBackend())
	f.setRules(callerpolicy.Rule{Principal: "tag:other", Methods: []string{"GET"}})
	base := serveFixture(t, f)
	f.who.set("owner@example.com", "nOWNER", "laptop")
	rd, closeStream := openTestStream(t, base)
	defer closeStream()
	t.Logf("tracked entries while person stream open: %d", f.rt.conns.active("docs"))
	f.setRules(
		callerpolicy.Rule{Principal: "tag:other", Methods: []string{"GET"}},
		callerpolicy.Rule{Principal: "node:nOWNER", Methods: []string{"GET"}, PathPrefixes: []string{"/status"}},
	)
	f.rt.applyPolicy(f.load(), callerT0)
	resp, err := http.Get(base + "/events")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	t.Logf("new GET /events from the node after the node: rule: %d", resp.StatusCode)
	if resp.StatusCode != 403 {
		t.Fatalf("new request should be refused, got %d", resp.StatusCode)
	}
	if streamAlive(rd, 700*time.Millisecond) {
		t.Fatalf("stream opened before the node: rule is still alive 700ms after apply; tracked=%d", f.rt.conns.active("docs"))
	}
}

// B: requests admitted in legacy mode never survive entering rules mode:
// the mode switch restarts the app node and rebuilds the gateway route, while
// rule edits inside rules mode do neither.
func TestCallerModeSwitchRestartsNodeAndRoute(t *testing.T) {
	legacy := registry.Service{Name: "docs", Type: registry.TypeProxy, Target: "http://127.0.0.1:9"}
	rules := legacy
	rules.CallerMode = callerpolicy.CallerModeRules
	rules.Callers = []callerpolicy.Rule{{Principal: "tag:other", Methods: []string{"GET"}}}
	edited := rules
	edited.Callers = append([]callerpolicy.Rule{{Principal: "tag:new", Methods: []string{"GET"}}}, rules.Callers...)
	edited.MachineNodes = []string{"node:nX"}
	if !serviceChangedWithFallback(legacy, rules, "") || !serviceChangedWithFallback(rules, legacy, "") {
		t.Fatal("entering or leaving rules mode keeps the app node and its legacy-admitted requests")
	}
	if routeServiceEqual(legacy, rules) {
		t.Fatal("entering rules mode keeps the gateway route and its legacy-admitted requests")
	}
	if serviceChangedWithFallback(rules, edited, "") || !routeServiceEqual(rules, edited) {
		t.Fatal("a rule edit inside rules mode restarts the node or rebuilds the route")
	}
}

// C: N1 "Headers, audit, limits and connection tracking reuse it".
func TestCallerDenialEventCarriesAttestation(t *testing.T) {
	f := newCallerFixture(t, nil, nil)
	f.setRules(callerpolicy.Rule{Principal: "tag:agent", Methods: []string{"GET"}, PathPrefixes: []string{"/api/"}})
	f.who.set("tagged-devices", "nAGENT", "agent", "tag:agent")
	if w := f.do("GET", "/api/x", nil); w.Code != 200 {
		t.Fatalf("admitted request: %d", w.Code)
	}
	ok := f.events.last(t)
	t.Logf("ALLOWED event: caller_kind=%q rule=%q request_id_set=%v identity.node=%q tags=%v reason=%q", ok.CallerKind, ok.Rule, ok.RequestID != "", ok.Identity.Node, ok.Identity.Tags, ok.Reason)
	if w := f.do("POST", "/api/x", nil); w.Code != 403 {
		t.Fatalf("denied request: %d", w.Code)
	}
	denied := f.events.last(t)
	t.Logf("DENIED  event: caller_kind=%q rule=%q request_id_set=%v identity.node=%q tags=%v reason=%q decision=%q", denied.CallerKind, denied.Rule, denied.RequestID != "", denied.Identity.Node, denied.Identity.Tags, denied.Reason, denied.Decision)
	if denied.CallerKind == "" || denied.Identity.Node == "" {
		t.Fatalf("denial event on the app node carries no caller_kind / attested identity")
	}
}

// D: caller rules on a Funnel service without a guest gate.
func TestCallerRulesRefusedOnFunnelWithoutGuestGate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.json")
	exp := time.Now().Add(24 * time.Hour).UTC()
	svc := registry.Service{Name: "pub", Type: registry.TypeProxy, Target: "http://127.0.0.1:9", Funnel: true, PublicAck: true, FunnelExpiresAt: &exp}
	if _, err := registry.Add(path, svc); err != nil {
		t.Fatalf("register funnel service: %v", err)
	}
	_, err := registry.SetCallersContext(context.Background(), path, "pub", []callerpolicy.Rule{{Principal: "tag:agent", Methods: []string{"GET"}}}, false, callerT0, nil)
	t.Logf("SetCallers on funnel service without guest gate: err=%v", err)
	if err == nil {
		t.Fatalf("caller rules accepted on a Funnel service; startNodeLocked installs no access middleware there (access == nil), so they are never enforced")
	}
}

// E: deadline timer re-arms in a loop while the wall clock is behind the highwater.
func TestCallerDeadlineTimerQuietWhileClockBehindHighwater(t *testing.T) {
	rt := newCallerRuntime()
	hw := time.Now()
	rt.clock.observe(hw)
	deadline := hw.Add(2 * time.Millisecond)
	reg := &registry.Registry{Services: []registry.Service{{Name: "docs", Type: registry.TypeProxy, CallerMode: callerpolicy.CallerModeRules, Callers: []callerpolicy.Rule{{Principal: "tag:a", Methods: []string{"GET"}, ExpiresAt: &deadline}}}}}
	var loads atomic.Int64
	rt.load = func() (*registry.Registry, error) { loads.Add(1); return reg, nil }
	rt.expire = func(string, time.Time) (bool, error) { return false, nil }
	old := serverNowFn
	back := hw.Add(-time.Hour)
	serverNowFn = func() time.Time { return back.Add(time.Since(hw)) }
	t.Cleanup(func() { rt.arm(nil, time.Time{}); serverNowFn = old })
	rt.applyPolicy(reg, serverNowFn())
	time.Sleep(500 * time.Millisecond)
	n := loads.Load()
	t.Logf("deadlinePassed registry loads in 500ms with clock 1h behind highwater and deadline highwater+2ms: %d", n)
	if n > 20 {
		t.Fatalf("deadline timer fired %d times in 500ms (re-arms every deadline-highwater while the clock is behind)", n)
	}
}

// F: WhoIs LocalAPI calls per request on the app node with the node's identity resolver wired as in startNodeLocked.
func TestCallerOneWhoIsPerRequestWithIdentityResolver(t *testing.T) {
	f := newCallerFixture(t, nil, nil)
	f.setRules(callerpolicy.Rule{Principal: "tag:agent", Methods: []string{"GET"}})
	f.who.set("tagged-devices", "nAGENT", "agent", "tag:agent")
	client := f.who.client()
	identity := NewStaticIdentityResolver(client)
	proxy, err := NewProxyHandlerWithOptions(f.svc.Target, identity, ProxyOptions{App: f.svc.Name})
	if err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return *f.now.Load() }
	access := peopleMiddleware(f.rt, f.path, f.svc, func() (*LocalClient, error) { return client, nil }, clock)
	f.handler = AccessEventMiddleware(f.svc, accesslog.Options{}, f.events, identity, clock, access(proxy))
	before := f.who.calls.Load()
	if w := f.do("GET", "/x", nil); w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	first := f.who.calls.Load() - before
	before = f.who.calls.Load()
	for i := 0; i < 10; i++ {
		f.do("GET", "/x", nil)
	}
	next := f.who.calls.Load() - before
	t.Logf("WhoIs LocalAPI calls: first request=%d, next 10 requests=%d", first, next)
	if first != 1 {
		t.Fatalf("first admitted request made %d WhoIs calls (gate + identity cache lookup in proxy Rewrite), contract says one", first)
	}
}

// M6: a latch write that fails is not retried for latchBackoff, so a caller
// looping on an expired, unlatched rule costs no registry read or log line.
func TestCallerLatchFailureBacksOff(t *testing.T) {
	f := newCallerFixture(t, nil, nil)
	past := callerT0.Add(-time.Hour)
	f.setRules(
		callerpolicy.Rule{Principal: "tag:agent", Methods: []string{"GET"}, ExpiresAt: &past},
		callerpolicy.Rule{Principal: "tag:agent", Methods: []string{"GET"}},
	)
	f.who.set("tagged-devices", "nA", "a", "tag:agent")
	var calls atomic.Int64
	f.rt.expire = func(string, time.Time) (bool, error) {
		calls.Add(1)
		return false, registry.CodedError{Code: "registry_unavailable", Message: "busy"}
	}
	for range 5 {
		if w := f.do("GET", "/x", nil); w.Code != 403 {
			t.Fatalf("latch failure admitted: %d", w.Code)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("latch attempts within the backoff = %d, want 1", got)
	}
}
