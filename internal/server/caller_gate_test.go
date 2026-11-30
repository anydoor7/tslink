package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/accesslog"
	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/config"
	"github.com/anydoor7/tslink/internal/registry"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"
)

var callerT0 = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

// switchableWhoIs answers WhoIs with whatever identity is current, so a test
// can change a node's tags between two requests.
type switchableWhoIs struct {
	cur   atomic.Pointer[apitype.WhoIsResponse]
	calls atomic.Int64
}

func (s *switchableWhoIs) set(login, stableID, name string, tags ...string) {
	s.cur.Store(&apitype.WhoIsResponse{UserProfile: &tailcfg.UserProfile{LoginName: login, DisplayName: login}, Node: &tailcfg.Node{StableID: tailcfg.StableNodeID(stableID), ComputedName: name, Tags: tags}})
}

func (s *switchableWhoIs) client() *LocalClient {
	return &LocalClient{OmitAuth: true, Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		s.calls.Add(1)
		body, _ := json.Marshal(s.cur.Load())
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})}
}

type callerEvents struct {
	mu     sync.Mutex
	events []accesslog.Event
}

func (c *callerEvents) Record(e accesslog.Event) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, e)
	return true
}

func (c *callerEvents) last(t *testing.T) accesslog.Event {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.events) == 0 {
		t.Fatal("no access event recorded")
	}
	return c.events[len(c.events)-1]
}

// callerFixture is one proxy app on its own node: access events, the people
// middleware with the caller gate, and the real reverse proxy to a backend
// that echoes what it received.
type callerFixture struct {
	t       testing.TB
	path    string
	svc     registry.Service
	who     *switchableWhoIs
	rt      *callerRuntime
	events  *callerEvents
	now     atomic.Pointer[time.Time]
	handler http.Handler
	backend *httptest.Server
}

type echoed struct {
	Path    string      `json:"path"`
	Method  string      `json:"method"`
	Headers http.Header `json:"headers"`
}

func newCallerFixture(t testing.TB, allowed []string, backend http.Handler) *callerFixture {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ConfigDirEnv, dir)
	f := &callerFixture{t: t, path: filepath.Join(dir, "registry.json"), who: &switchableWhoIs{}, rt: newCallerRuntime(), events: &callerEvents{}}
	f.setNow(callerT0)
	if backend == nil {
		backend = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(echoed{Path: r.URL.EscapedPath(), Method: r.Method, Headers: r.Header})
		})
	}
	f.backend = httptest.NewServer(backend)
	t.Cleanup(f.backend.Close)
	f.svc = registry.Service{Name: "docs", Type: registry.TypeProxy, Target: f.backend.URL, AllowedUsers: allowed}
	if _, err := registry.Add(f.path, f.svc); err != nil {
		t.Fatal(err)
	}
	f.rebuildProxy(f.svc.Target)
	return f
}

// rebuildProxy points the fixture's reverse proxy at target.
func (f *callerFixture) rebuildProxy(target string) {
	f.t.Helper()
	proxy, err := NewProxyHandlerWithOptions(target, nil, ProxyOptions{App: f.svc.Name})
	if err != nil {
		f.t.Fatal(err)
	}
	clock := func() time.Time { return *f.now.Load() }
	client := f.who.client()
	access := peopleMiddleware(f.rt, f.path, f.svc, func() (*LocalClient, error) { return client, nil }, clock)
	f.handler = AccessEventMiddleware(f.svc, accesslog.Options{}, f.events, nil, clock, access(proxy))
}

func (f *callerFixture) setNow(t time.Time) { f.now.Store(&t) }

func (f *callerFixture) setRules(rules ...callerpolicy.Rule) {
	f.t.Helper()
	if _, err := registry.SetCallersContext(context.Background(), f.path, f.svc.Name, rules, false, callerT0, nil); err != nil {
		f.t.Fatal(err)
	}
}

func (f *callerFixture) load() *registry.Registry {
	f.t.Helper()
	reg, err := registry.Load(f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	return reg
}

// do sends a request with a raw request target, as a client on the wire
// would, so escaped paths reach the gate unnormalized.
func (f *callerFixture) do(method, target string, header http.Header) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequest(method, "https://docs.test/", nil)
	r.RequestURI = target
	u, err := url.ParseRequestURI(target)
	if err != nil {
		f.t.Fatal(err)
	}
	r.URL = u
	r.RemoteAddr = "100.64.0.9:41000"
	for k, vs := range header {
		r.Header[k] = vs
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

func errorCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("not an error envelope (%d): %q", w.Code, w.Body.String())
	}
	return envelope.Error.Code
}

func echo(t *testing.T, w *httptest.ResponseRecorder) echoed {
	t.Helper()
	if w.Code != 200 {
		t.Fatalf("status %d, want 200: %s", w.Code, w.Body.String())
	}
	var e echoed
	if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
		t.Fatalf("backend did not answer: %q", w.Body.String())
	}
	return e
}

func TestCallerGateNegativeMatrixOnAppNode(t *testing.T) {
	f := newCallerFixture(t, nil, nil)
	past := callerT0.Add(-time.Minute)
	f.setRules(
		callerpolicy.Rule{Principal: "tag:agent-review", Methods: []string{"GET", "HEAD"}, PathPrefixes: []string{"/api/"}},
		callerpolicy.Rule{Principal: "tag:agent-write", Methods: []string{"POST"}, PathPrefixes: []string{"/api/jobs/"}},
		callerpolicy.Rule{Principal: "tag:agent-admin", Methods: []string{"GET"}, PathPrefixes: []string{"/admin/"}},
		callerpolicy.Rule{Principal: "tag:agent-old", Methods: []string{"GET"}, ExpiresAt: &past},
		callerpolicy.Rule{Principal: "node:nOWNER", Methods: []string{"GET"}, PathPrefixes: []string{"/status"}},
	)
	cases := []struct {
		name, login, node string
		tags              []string
		method, target    string
		upgrade           bool
		status            int
		code              string
	}{
		{"read allowed", "tagged-devices", "nA", []string{"tag:agent-review"}, "GET", "/api/x", false, 200, ""},
		{"method", "tagged-devices", "nA", []string{"tag:agent-review"}, "DELETE", "/api/x", false, 403, "method_not_allowed"},
		{"path", "tagged-devices", "nA", []string{"tag:agent-review"}, "GET", "/admin/", false, 403, "path_not_allowed"},
		{"segment boundary", "tagged-devices", "nA", []string{"tag:agent-review"}, "GET", "/apix", false, 403, "path_not_allowed"},
		{"upgrade", "tagged-devices", "nA", []string{"tag:agent-review"}, "GET", "/api/ws", true, 403, "upgrade_not_allowed"},
		{"unnamed tag", "tagged-devices", "nB", []string{"tag:stranger"}, "GET", "/api/x", false, 403, "no_grant"},
		{"cross rule write", "tagged-devices", "nC", []string{"tag:agent-review", "tag:agent-admin"}, "POST", "/admin/x", false, 403, "method_not_allowed"},
		{"cross rule read", "tagged-devices", "nC", []string{"tag:agent-write", "tag:agent-admin"}, "POST", "/admin/x", false, 403, "path_not_allowed"},
		{"multi tag own rule", "tagged-devices", "nC", []string{"tag:agent-write", "tag:agent-admin"}, "POST", "/api/jobs/1", false, 200, ""},
		{"expired", "tagged-devices", "nD", []string{"tag:agent-old"}, "GET", "/", false, 403, "caller_rule_expired"},
		{"node rule overrides owner", "owner@example.com", "nOWNER", nil, "GET", "/status", false, 200, ""},
		{"node rule limits owner", "owner@example.com", "nOWNER", nil, "GET", "/api/x", false, 403, "path_not_allowed"},
		{"person untouched", "alice@example.com", "nALICE", nil, "DELETE", "/anything", false, 200, ""},
		{"encoded dot dot", "tagged-devices", "nA", []string{"tag:agent-review"}, "GET", "/api/%2e%2e/admin/", false, 400, "path_noncanonical"},
		{"encoded slash", "tagged-devices", "nA", []string{"tag:agent-review"}, "GET", "/api%2f..%2fadmin", false, 400, "path_noncanonical"},
		{"double encoded", "tagged-devices", "nA", []string{"tag:agent-review"}, "GET", "/api/%252e%252e/admin", false, 400, "path_noncanonical"},
		{"backslash", "tagged-devices", "nA", []string{"tag:agent-review"}, "GET", `/api/..\admin`, false, 400, "path_noncanonical"},
		{"semicolon", "tagged-devices", "nA", []string{"tag:agent-review"}, "GET", "/api/;/../admin", false, 400, "path_noncanonical"},
		{"empty segment", "tagged-devices", "nA", []string{"tag:agent-review"}, "GET", "/api//x", false, 400, "path_noncanonical"},
		{"dot segment", "tagged-devices", "nA", []string{"tag:agent-review"}, "GET", "/api/../admin/", false, 400, "path_noncanonical"},
		{"person noncanonical too", "alice@example.com", "nALICE", nil, "GET", "/a/%2e%2e/b", false, 400, "path_noncanonical"},
		{"absolute uri", "tagged-devices", "nA", []string{"tag:agent-review"}, "GET", "http://evil.example/api/x", false, 403, "no_grant"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f.who.set(tc.login, tc.node, "host-"+tc.node, tc.tags...)
			h := http.Header{}
			if tc.upgrade {
				h.Set("Connection", "Upgrade")
				h.Set("Upgrade", "websocket")
			}
			w := f.do(tc.method, tc.target, h)
			if w.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.status, w.Body.String())
			}
			if tc.code != "" {
				if got := errorCode(t, w); got != tc.code {
					t.Fatalf("code %q, want %q", got, tc.code)
				}
				if e := f.events.last(t); e.Decision != "denied" || e.Reason != tc.code {
					t.Fatalf("access event %s/%s, want denied/%s", e.Decision, e.Reason, tc.code)
				}
			}
		})
	}
	// The expired rule was latched durably and moved the policy revision.
	reg := f.load()
	if !reg.Services[0].Callers[3].Expired {
		t.Fatal("expired rule was not latched")
	}
	if reg.Policy == nil || reg.Policy.PolicyRevision < 2 {
		t.Fatalf("latch write did not raise policy_revision: %+v", reg.Policy)
	}
}

func TestCallerGateCONNECTRefused(t *testing.T) {
	f := newCallerFixture(t, nil, nil)
	f.setRules(callerpolicy.Rule{Principal: "tag:a", Methods: []string{"*"}, AllMethodsAck: true})
	f.who.set("tagged-devices", "nA", "a", "tag:a")
	r := httptest.NewRequest("CONNECT", "https://docs.test/", nil)
	r.URL.Path, r.RequestURI = "", "docs.test:443"
	r.Host = "docs.test:443"
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	if w.Code != 403 || errorCode(t, w) != "no_grant" {
		t.Fatalf("CONNECT got %d %s", w.Code, w.Body.String())
	}
}

func TestCallerGateHeadersFromAttestationAndForgeriesStripped(t *testing.T) {
	f := newCallerFixture(t, nil, nil)
	f.setRules(callerpolicy.Rule{Principal: "tag:agent", Methods: []string{"GET"}})
	f.who.set("tagged-devices", "nSTABLE1", "builder", "tag:agent", "tag:ci")
	forged := http.Header{}
	for _, k := range []string{"X-TSLink-Caller-Tags", "X-Tslink-Caller-Kind", "X_TSLINK_CALLER_RULE", "x_tslink_request_id", "X-TSLink-Caller-Node-ID", "X-Tailscale-User-Login", "X_Tailscale_User_Name", "Tailscale-User-Login", "TAILSCALE_USER_PICTURE", "X-TSLink-Anything"} {
		forged[k] = []string{"tag:admin-forged"}
	}
	e := echo(t, f.do("GET", "/x", forged))
	for k, vs := range e.Headers {
		for _, v := range vs {
			if v == "tag:admin-forged" {
				t.Errorf("forged header %s reached the backend", k)
			}
		}
	}
	want := map[string]string{
		"X-Tslink-Caller-Kind":    "machine",
		"X-Tslink-Caller-Node":    "builder",
		"X-Tslink-Caller-Node-Id": "nSTABLE1",
		"X-Tslink-Caller-Tags":    "tag:agent,tag:ci",
		"X-Tslink-Caller-Rule":    "1",
	}
	for k, v := range want {
		if got := e.Headers.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	requestID := e.Headers.Get("X-Tslink-Request-Id")
	if requestID == "" {
		t.Fatal("no request ID injected")
	}
	ev := f.events.last(t)
	if ev.CallerKind != "machine" || ev.Rule != "1" || ev.RequestID != requestID {
		t.Fatalf("access event caller fields %q/%q/%q, want machine/1/%s", ev.CallerKind, ev.Rule, ev.RequestID, requestID)
	}
	// One fresh WhoIs per request: authorization, headers and the event all
	// read it; nothing looks the caller up again.
	before := f.who.calls.Load()
	f.do("GET", "/y", nil)
	if got := f.who.calls.Load() - before; got != 1 {
		t.Fatalf("WhoIs calls per request = %d, want 1", got)
	}
	// A person is attested too, without tags or rule.
	f.who.set("alice@example.com", "nALICE", "alice-laptop")
	e = echo(t, f.do("GET", "/z", forged))
	if e.Headers.Get("X-Tslink-Caller-Kind") != "person" || e.Headers.Get("X-Tslink-Caller-Tags") != "" || e.Headers.Get("X-Tslink-Caller-Rule") != "" {
		t.Fatalf("person headers = %v", e.Headers)
	}
	if e.Headers.Get("X-Tailscale-User-Login") != "alice@example.com" {
		t.Fatalf("legacy identity header = %q", e.Headers.Get("X-Tailscale-User-Login"))
	}
}

func TestCallerGateLegacyServiceUnchanged(t *testing.T) {
	f := newCallerFixture(t, nil, nil)
	f.who.set("tagged-devices", "nA", "a", "tag:anything")
	forged := http.Header{"X-Tslink-Caller-Kind": {"machine"}}
	e := echo(t, f.do("GET", "/a/%2e%2e/b", forged))
	if e.Headers.Get("X-Tslink-Caller-Kind") != "" {
		t.Fatal("a legacy service injected or passed caller headers")
	}
	if f.who.calls.Load() != 0 {
		t.Fatal("a legacy service without an allow list started calling WhoIs")
	}
}

func TestCallerGateTagRevocationAppliesToTheNextRequest(t *testing.T) {
	f := newCallerFixture(t, []string{"alice@example.com"}, nil)
	f.setRules(callerpolicy.Rule{Principal: "tag:agent", Methods: []string{"GET"}})
	f.who.set("tagged-devices", "nA", "a", "tag:agent")
	echo(t, f.do("GET", "/x", nil))
	f.who.set("tagged-devices", "nA", "a", "tag:other")
	if w := f.do("GET", "/x", nil); w.Code != 403 || errorCode(t, w) != "no_grant" {
		t.Fatalf("after tag removal got %d %s", w.Code, w.Body.String())
	}
}

func TestCallerGateClearReplaceExpireNeverWiden(t *testing.T) {
	future := callerT0.Add(time.Hour)
	for _, how := range []string{"clear", "replace", "expire"} {
		for _, who := range []string{"tagged", "untagged node"} {
			t.Run(how+"/"+who, func(t *testing.T) {
				f := newCallerFixture(t, nil, nil)
				principal := "tag:agent"
				if who == "untagged node" {
					principal = "node:nOWNER"
					f.who.set("owner@example.com", "nOWNER", "owner-mac")
				} else {
					f.who.set("tagged-devices", "nA", "a", "tag:agent")
				}
				f.setRules(callerpolicy.Rule{Principal: principal, Methods: []string{"GET"}, ExpiresAt: &future})
				echo(t, f.do("GET", "/x", nil))
				switch how {
				case "clear":
					if _, err := registry.ClearCallersContext(context.Background(), f.path, "docs", nil); err != nil {
						t.Fatal(err)
					}
				case "replace":
					f.setRules(callerpolicy.Rule{Principal: "tag:someone-else", Methods: []string{"GET"}})
				case "expire":
					f.setNow(future.Add(time.Second))
				}
				w := f.do("GET", "/x", nil)
				if w.Code != 403 {
					t.Fatalf("after %s the former caller got %d: %s", how, w.Code, w.Body.String())
				}
				svc := f.load().Services[0]
				if svc.CallerMode != callerpolicy.CallerModeRules {
					t.Fatalf("caller_mode = %q after %s", svc.CallerMode, how)
				}
			})
		}
	}
}

func TestCallerGateLimits(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 4)
	f := newCallerFixture(t, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			entered <- struct{}{}
			<-release
		}
		w.WriteHeader(200)
	}))
	f.setRules(callerpolicy.Rule{Principal: "tag:agent", Methods: []string{"GET"}, Rate: "2/h", MaxConcurrent: 1})
	f.who.set("tagged-devices", "nA", "a", "tag:agent")
	done := make(chan int)
	go func() { done <- f.do("GET", "/slow", nil).Code }()
	<-entered
	w := f.do("GET", "/fast", nil)
	if w.Code != 429 || errorCode(t, w) != "concurrency_limited" || w.Header().Get("Retry-After") == "" {
		t.Fatalf("concurrent request got %d %s retry=%q", w.Code, w.Body.String(), w.Header().Get("Retry-After"))
	}
	close(release)
	if code := <-done; code != 200 {
		t.Fatalf("slow request = %d", code)
	}
	if got := f.rt.limiter.Active("docs", "nA"); got != 0 {
		t.Fatalf("slot not returned: active %d", got)
	}
	if w := f.do("GET", "/fast", nil); w.Code != 200 {
		t.Fatalf("second token refused: %d %s", w.Code, w.Body.String())
	}
	w = f.do("GET", "/fast", nil)
	if w.Code != 429 || errorCode(t, w) != "rate_limited" {
		t.Fatalf("third request in the hour got %d %s", w.Code, w.Body.String())
	}
	// Switching to another rule naming the same node keeps the same key.
	f.setRules(
		callerpolicy.Rule{Principal: "tag:agent", Methods: []string{"GET"}, Rate: "2/h", MaxConcurrent: 1},
		callerpolicy.Rule{Principal: "tag:agent", Methods: []string{"HEAD"}},
	)
	if w := f.do("HEAD", "/fast", nil); w.Code != 429 {
		t.Fatalf("another rule bypassed the node's quota: %d", w.Code)
	}
}

func TestCallerGateClockMovedBackKeepsDeadlinesPassed(t *testing.T) {
	f := newCallerFixture(t, nil, nil)
	deadline := callerT0.Add(time.Hour)
	f.setRules(callerpolicy.Rule{Principal: "tag:agent", Methods: []string{"GET"}, ExpiresAt: &deadline})
	f.who.set("tagged-devices", "nA", "a", "tag:agent")
	dir := filepath.Dir(f.path)
	// A previous daemon saw a time after the deadline and persisted it; the
	// latch was never written (say the daemon was killed first).
	prev := newCallerRuntime()
	prev.clock.observe(deadline.Add(time.Minute))
	prev.clock.persist(dir)
	f.rt.clock.load(dir)
	f.rt.expire = func(string, time.Time) (bool, error) { return false, nil } // keep the latch unwritten
	f.setNow(callerT0)                                                        // clock moved back an hour
	if w := f.do("GET", "/x", nil); w.Code != 403 {
		t.Fatalf("rule revived by a clock moved back: %d %s", w.Code, w.Body.String())
	}
}

func TestCallerGateLatchFailureRefuses(t *testing.T) {
	f := newCallerFixture(t, nil, nil)
	past := callerT0.Add(-time.Hour)
	f.setRules(
		callerpolicy.Rule{Principal: "tag:agent", Methods: []string{"GET"}, ExpiresAt: &past},
		callerpolicy.Rule{Principal: "tag:agent", Methods: []string{"GET"}},
	)
	f.who.set("tagged-devices", "nA", "a", "tag:agent")
	f.rt.expire = func(string, time.Time) (bool, error) {
		return false, registry.CodedError{Code: "registry_unavailable", Message: "busy"}
	}
	if w := f.do("GET", "/x", nil); w.Code != 403 || errorCode(t, w) != "registry_unavailable" {
		t.Fatalf("latch failure got %d %s", w.Code, w.Body.String())
	}
}

// sseBackend streams one event per 20ms until the client goes away.
func sseBackend() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			if _, err := io.WriteString(w, "event: tick\ndata: x\n\n"); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	})
}

// serveFixture puts the fixture's handler behind a real HTTP server so
// streams and upgrades behave as on a node.
func serveFixture(t *testing.T, f *callerFixture) string {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = "100.64.0.9:41000"
		f.handler.ServeHTTP(w, r)
	}))
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestCallerRuleExpiryEndsOnlyStreamsItAloneAdmitted(t *testing.T) {
	f := newCallerFixture(t, nil, sseBackend())
	deadline := callerT0.Add(time.Hour)
	f.setRules(
		callerpolicy.Rule{Principal: "tag:temp", Methods: []string{"GET"}, ExpiresAt: &deadline},
		callerpolicy.Rule{Principal: "tag:keep", Methods: []string{"GET"}},
	)
	base := serveFixture(t, f)
	open := func(tag, node string) (*bufio.Reader, func()) {
		f.who.set("tagged-devices", node, node, tag)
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
	temp, closeTemp := open("tag:temp", "nTEMP")
	defer closeTemp()
	keep, closeKeep := open("tag:keep", "nKEEP")
	defer closeKeep()
	if n := f.rt.conns.active("docs"); n != 2 {
		t.Fatalf("tracked streams = %d, want 2", n)
	}
	f.rt.applyPolicy(f.load(), deadline.Add(time.Second))
	ended := make(chan error, 1)
	go func() {
		for {
			if _, err := temp.ReadString('\n'); err != nil {
				ended <- err
				return
			}
		}
	}()
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("stream admitted only by the expired rule survived its deadline")
	}
	if _, err := keep.ReadString('\n'); err != nil {
		t.Fatalf("stream admitted by a live rule was cut: %v", err)
	}
	deadlineWait := time.Now().Add(2 * time.Second)
	for f.rt.conns.active("docs") != 1 && time.Now().Before(deadlineWait) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := f.rt.conns.active("docs"); n != 1 {
		t.Fatalf("tracked streams after expiry = %d, want 1", n)
	}
}

func TestCallerDeadlineTimerFiresWithoutARequest(t *testing.T) {
	f := newCallerFixture(t, nil, sseBackend())
	realNow := time.Now()
	f.setNow(realNow)
	old := serverNowFn
	serverNowFn = time.Now
	t.Cleanup(func() { serverNowFn = old })
	deadline := realNow.Add(300 * time.Millisecond)
	f.setRules(callerpolicy.Rule{Principal: "tag:temp", Methods: []string{"GET"}, ExpiresAt: &deadline})
	ctx, cancel := context.WithCancel(context.Background())
	stopped := f.rt.start(ctx, filepath.Dir(f.path), f.path)
	// Stop the tick, which persists into the test's temp dir, before the
	// dir is removed.
	defer func() { cancel(); <-stopped }()
	f.rt.applyPolicy(f.load(), realNow)
	base := serveFixture(t, f)
	f.who.set("tagged-devices", "nTEMP", "temp", "tag:temp")
	resp, err := http.Get(base + "/events")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("stream: %v %v", err, resp)
	}
	defer resp.Body.Close()
	start := time.Now()
	// The cut surfaces as EOF or as a reset; only its timing is asserted.
	_, _ = io.Copy(io.Discard, resp.Body)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("stream ended %v after open; deadline was 300ms", elapsed)
	}
	reg := f.load()
	deadlineWait := time.Now().Add(2 * time.Second)
	for !reg.Services[0].Callers[0].Expired && time.Now().Before(deadlineWait) {
		time.Sleep(20 * time.Millisecond)
		reg = f.load()
	}
	if !reg.Services[0].Callers[0].Expired {
		t.Fatal("deadline timer did not latch the rule")
	}
}

// wsBackend echoes bytes on a hijacked upgrade, like a WebSocket after its
// handshake.
func wsBackend() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "" {
			w.WriteHeader(200)
			return
		}
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", "websocket")
		w.WriteHeader(http.StatusSwitchingProtocols)
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = rw.Flush()
		_, _ = io.Copy(conn, rw)
	})
}

func dialUpgrade(t *testing.T, base, path string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: docs.test\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	rd := bufio.NewReader(conn)
	resp, err := http.ReadResponse(rd, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("upgrade refused: %d %s", resp.StatusCode, body)
	}
	return conn, rd
}

func roundTrip(conn net.Conn, rd *bufio.Reader, msg string) error {
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(conn, msg+"\n"); err != nil {
		return err
	}
	got, err := rd.ReadString('\n')
	if err == nil && got != msg+"\n" {
		err = io.ErrUnexpectedEOF
	}
	return err
}

func TestCallerRuleChangeKeepsUpgradedConnectionStillAdmitted(t *testing.T) {
	f := newCallerFixture(t, nil, wsBackend())
	f.setRules(callerpolicy.Rule{Principal: "tag:term", Methods: []string{"GET"}, Upgrade: true, PathPrefixes: []string{"/ws"}})
	f.who.set("tagged-devices", "nT", "term", "tag:term")
	base := serveFixture(t, f)
	conn, rd := dialUpgrade(t, base, "/ws")
	defer conn.Close()
	if err := roundTrip(conn, rd, "hello"); err != nil {
		t.Fatal(err)
	}
	// Add an unrelated rule: the node is not rebuilt (callers are not part of
	// a node's or a route's identity) and the open connection stays.
	before := f.load().Services[0]
	f.setRules(
		callerpolicy.Rule{Principal: "tag:term", Methods: []string{"GET"}, Upgrade: true, PathPrefixes: []string{"/ws"}},
		callerpolicy.Rule{Principal: "tag:reader", Methods: []string{"GET"}},
	)
	after := f.load().Services[0]
	if serviceChangedWithFallback(before, after, "") {
		t.Fatal("a caller rule change restarts the app node")
	}
	if !routeServiceEqual(before, after) {
		t.Fatal("a caller rule change rebuilds the gateway route")
	}
	f.rt.applyPolicy(f.load(), callerT0)
	if err := roundTrip(conn, rd, "still here"); err != nil {
		t.Fatalf("upgraded connection cut by an unrelated rule change: %v", err)
	}
	// Replacing the rule so it no longer admits upgrades ends the connection.
	f.setRules(callerpolicy.Rule{Principal: "tag:term", Methods: []string{"GET"}, PathPrefixes: []string{"/ws"}})
	f.rt.applyPolicy(f.load(), callerT0)
	if err := roundTrip(conn, rd, "gone"); err == nil {
		t.Fatal("upgraded connection survived losing its rule")
	}
}

func routeServiceEqual(a, b registry.Service) bool {
	x, _ := json.Marshal(routeService(a))
	y, _ := json.Marshal(routeService(b))
	return string(x) == string(y)
}
