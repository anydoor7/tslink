package server

import (
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
)

// worstCaseRules is the largest rule set the bounds allow: every rule names
// another principal except the last, each with the maximum number of long
// prefixes, so a request walks the whole list before it matches.
func worstCaseRules() []callerpolicy.Rule {
	rules := make([]callerpolicy.Rule, 0, callerpolicy.MaxRulesPerService)
	for i := 0; i < callerpolicy.MaxRulesPerService; i++ {
		principal := fmt.Sprintf("tag:other-%d", i)
		if i == callerpolicy.MaxRulesPerService-1 {
			principal = "tag:agent"
		}
		prefixes := make([]string, 0, callerpolicy.MaxPathPrefixesPerRule)
		for j := 0; j < callerpolicy.MaxPathPrefixesPerRule; j++ {
			prefixes = append(prefixes, fmt.Sprintf("/p%02d/%s/", j, strings.Repeat("x", 200)))
		}
		prefixes[len(prefixes)-1] = "/api/"
		rules = append(rules, callerpolicy.Rule{Principal: principal, Methods: []string{"GET"}, PathPrefixes: prefixes, Rate: "100000/s", Burst: 100000, MaxConcurrent: 4096})
	}
	return rules
}

var callerBench = flag.Bool("caller-bench", false, "run the caller gate 1k rps latency budget")

func BenchmarkCallerGateLegacyBaseline(b *testing.B) {
	f := newCallerFixture(b, nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	f.who.set("tagged-devices", "nA", "agent", "tag:agent")
	for b.Loop() {
		if w := f.do("GET", "/api/x", nil); w.Code != 200 {
			b.Fatalf("status %d", w.Code)
		}
	}
}

func BenchmarkCallerGateWorstCaseRules(b *testing.B) {
	f := newCallerFixture(b, nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	f.setRules(worstCaseRules()...)
	f.who.set("tagged-devices", "nA", "agent", "tag:agent")
	b.ResetTimer()
	for b.Loop() {
		if w := f.do("GET", "/api/x", nil); w.Code != 200 {
			b.Fatalf("status %d", w.Code)
		}
	}
}

// TestCallerGateThroughputBudget paces 1000 requests per second through a
// real HTTP server to the same app twice -- legacy access, then the
// worst-case rule set -- and requires the gate's p99 cost to stay under 1ms.
// It is a load measurement, so it runs only with -caller-bench on a quiet
// machine.
func TestCallerGateThroughputBudget(t *testing.T) {
	if !*callerBench {
		t.Skip("run with -args -caller-bench for the 1k rps latency budget")
	}
	const rps, seconds = 1000, 5
	measure := func(rules bool) []time.Duration {
		f := newCallerFixture(t, nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
		if rules {
			f.setRules(worstCaseRules()...)
		}
		f.who.set("tagged-devices", "nA", "agent", "tag:agent")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.RemoteAddr = "100.64.0.9:41000"
			f.handler.ServeHTTP(w, r)
		}))
		defer srv.Close()
		client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 256}}
		var mu sync.Mutex
		var lat []time.Duration
		var wg sync.WaitGroup
		tick := time.NewTicker(time.Second / rps)
		defer tick.Stop()
		for i := 0; i < rps*seconds; i++ {
			<-tick.C
			wg.Add(1)
			go func() {
				defer wg.Done()
				start := time.Now()
				resp, err := client.Get(srv.URL + "/api/x")
				d := time.Since(start)
				if err != nil || resp.StatusCode != 200 {
					t.Errorf("request failed: %v %v", err, resp)
					return
				}
				resp.Body.Close()
				mu.Lock()
				lat = append(lat, d)
				mu.Unlock()
			}()
		}
		wg.Wait()
		slices.Sort(lat)
		return lat
	}
	pct := func(l []time.Duration, p float64) time.Duration { return l[int(float64(len(l)-1)*p)] }
	legacy := measure(false)
	gated := measure(true)
	t.Logf("legacy p50 %v p99 %v; caller rules p50 %v p99 %v; p99 delta %v (n=%d each)", pct(legacy, .5), pct(legacy, .99), pct(gated, .5), pct(gated, .99), pct(gated, .99)-pct(legacy, .99), len(gated))
	if delta := pct(gated, .99) - pct(legacy, .99); delta > time.Millisecond {
		t.Fatalf("caller gate p99 cost %v exceeds 1ms", delta)
	}
}
