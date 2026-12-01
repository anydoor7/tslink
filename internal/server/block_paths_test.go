package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/config"
	"github.com/anydoor7/tslink/internal/health"
	"github.com/anydoor7/tslink/internal/registry"
	runtimesnapshot "github.com/anydoor7/tslink/internal/runtime"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"
)

func isolateApp(app, principal string, revision uint64, now time.Time) *registry.Registry {
	return &registry.Registry{Blocks: []registry.Block{{
		ID: fmt.Sprintf("b_%d", revision), Kind: registry.BlockKindIsolate, Principal: principal,
		Scope: registry.BlockScope{Apps: []string{app}}, Reason: "stop", By: "o", Revision: revision, CreatedAt: now,
	}}}
}

// A WebSocket-style upgrade through the real reverse proxy behind the app
// node's admission point: the proxy's cached WhoIs becomes the entry's
// attestation, so an isolate of another node leaves the tunnel open, and an
// isolate of the caller's node cuts it within 2s.
func TestUpgradeThroughTheProxyIsDecidedByItsAttestationAndCut(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_ = rw.Flush()
		_, _ = io.Copy(rw, rw) // echo tunnel
	}))
	defer backend.Close()
	rt := newCallerRuntime()
	who := &apitype.WhoIsResponse{
		UserProfile: &tailcfg.UserProfile{LoginName: "agent"},
		Node:        &tailcfg.Node{ComputedName: "agent-1", Tags: []string{"tag:agent-x"}, StableID: "n1"},
	}
	proxy, err := NewProxyHandlerWithOptions(backend.URL, NewStaticIdentityResolver(fakeWhoIsClient(t, who, nil)), ProxyOptions{
		App: "app", Dialer: rt.guardDialer(&net.Dialer{}),
		TrackAttestation: func(ctx context.Context, w *apitype.WhoIsResponse) {
			rt.trackAttestation(ctx, cachedAttestation(w))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := registry.Service{Name: "app", Type: registry.TypeProxy, Target: backend.URL}
	front := httptest.NewServer(rt.policyAdmission(svc, nil, proxy))
	defer front.Close()
	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = fmt.Fprint(conn, "GET / HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	br := bufio.NewReader(conn)
	if line, _ := br.ReadString('\n'); !strings.Contains(line, "101") {
		t.Fatalf("status %q", line)
	}
	for {
		if l, err := br.ReadString('\n'); err != nil || l == "\r\n" {
			break
		}
	}
	echo := func(msg string) error {
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		if _, err := io.WriteString(conn, msg); err != nil {
			return err
		}
		buf := make([]byte, len(msg))
		_, err := io.ReadFull(br, buf)
		return err
	}
	if err := echo("a"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	rt.applyPolicy(isolateApp("app", "node:n2", 1, now), now)
	if err := echo("b"); err != nil {
		t.Fatalf("isolate of another node cut the tunnel: %v", err)
	}
	start := time.Now()
	rt.applyPolicy(isolateApp("app", "node:n1", 2, now), now)
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, rerr := br.ReadByte()
	if rerr == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("tunnel not cut within 2s (err %v after %v)", rerr, time.Since(start))
	}
}

// Adding a port to the deny list closes the live upstream connections a
// guarded dialer made to it (active streams and idle pooled ones alike),
// and leaves connections to other ports alone.
func TestHotDenyClosesLiveUpstreamConnectionsToThatPort(t *testing.T) {
	listen := func() (net.Listener, int) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
			}
		}()
		return ln, ln.Addr().(*net.TCPAddr).Port
	}
	deniedLn, deniedPort := listen()
	defer deniedLn.Close()
	keptLn, _ := listen()
	defer keptLn.Close()
	rt := newCallerRuntime()
	dial := rt.guardDial((&net.Dialer{}).DialContext)
	denied, err := dial(context.Background(), "tcp", deniedLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer denied.Close()
	kept, err := dial(context.Background(), "tcp", keptLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer kept.Close()
	now := time.Now()
	rt.applyPolicy(&registry.Registry{Policy: &registry.Policy{PolicyRevision: 3, UpstreamDenyPorts: []int{deniedPort}}}, now)
	_ = denied.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := denied.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection to a newly denied port still open")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("connection to a newly denied port not closed within 2s")
	}
	_ = kept.SetDeadline(time.Now().Add(time.Second))
	if _, err := io.WriteString(kept, "k"); err != nil {
		t.Fatalf("connection to an allowed port closed: %v", err)
	}
	if _, err := io.ReadFull(kept, make([]byte, 1)); err != nil {
		t.Fatalf("connection to an allowed port closed: %v", err)
	}
	if _, err := dial(context.Background(), "tcp", deniedLn.Addr().String()); !errors.As(err, new(errUpstreamPortDenied)) {
		t.Fatalf("new dial to the denied port = %v", err)
	}
}

// A deny list installed while a dial is in flight: the check before the dial
// passed, so the recheck after tracking must refuse and close it.
func TestGuardDialRefusesWhenTheDenyListLandsDuringTheDial(t *testing.T) {
	rt := newCallerRuntime()
	var peer net.Conn
	dial := rt.guardDial(func(context.Context, string, string) (net.Conn, error) {
		rt.policyMu.Lock()
		rt.policy = installedPolicy{deny: []int{7443}}
		rt.policyMu.Unlock()
		local, remote := net.Pipe()
		peer = remote
		return local, nil
	})
	conn, err := dial(context.Background(), "tcp", "127.0.0.1:7443")
	if conn != nil || !errors.As(err, new(errUpstreamPortDenied)) {
		t.Fatalf("dial = %v, %v; want the deny refusal", conn, err)
	}
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("refused connection left open: %v", err)
	}
}

// Under an isolate covering the app, an admission whose caller cannot be
// identified is refused as isolated (fail-closed), never admitted.
func TestAdmitWithoutIdentityUnderAnIsolateFailsClosed(t *testing.T) {
	now := time.Date(2030, 4, 6, 0, 0, 0, 0, time.UTC)
	rt := newCallerRuntime()
	rt.policy = installedPolicyOf(isolateApp("app", "tag:agent-x", 1, now))
	for name, identify := range map[string]func(context.Context) *attestation{
		"no identify":   nil,
		"WhoIs failure": func(context.Context) *attestation { return nil },
	} {
		_, done, d := rt.admit(context.Background(), &trackedConn{service: "app", identify: identify})
		if d.Reason != callerpolicy.ReasonIsolated {
			if done != nil {
				done()
			}
			t.Fatalf("%s: admit = %+v, want isolated", name, d)
		}
	}
	if _, done, d := rt.admit(context.Background(), &trackedConn{service: "other"}); d.Reason != "" {
		t.Fatalf("app outside the isolate refused: %+v", d)
	} else {
		done()
	}
}

// The people check reuses the admission WhoIs; one without a user profile is
// refused like the fresh path refuses it, not dereferenced.
func TestPeopleRefusesACachedAdmissionWhoIsWithoutUserProfile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ConfigDirEnv, dir)
	t.Setenv("TSLINK_DISABLE_KEYRING", "1")
	path := filepath.Join(dir, "registry.json")
	if err := registry.SetPortal(path, &registry.PortalConfig{Enabled: true, Hostname: "home", Owner: "owner", Admins: []string{"admin"}, Gateway: &registry.GatewayConfig{Enabled: true, Ports: registry.DefaultGatewayPorts()}}); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Add(path, registry.Service{Name: "photos", Type: registry.TypeProxy, Target: "http://127.0.0.1:9", PortalOnly: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.MutateService(path, "photos", func(s registry.Service) (registry.Service, error) { s.PortalOnly = false; return s, nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.ChangePerson(path, "alice", []string{"photos"}, nil, true, false); err != nil {
		t.Fatal(err)
	}
	reg, err := registry.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	var svc registry.Service
	for _, s := range reg.Services {
		if s.Name == "photos" {
			svc = s
		}
	}
	noProfile := &apitype.WhoIsResponse{Node: &tailcfg.Node{ComputedName: "phone", StableID: "n1"}}
	served := false
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { served = true })
	rt := newCallerRuntime()
	mw := peopleMiddleware(rt, path, svc, func() (*LocalClient, error) { return fakeWhoIsClient(t, noProfile, nil), nil }, time.Now)(next)
	ctx, done := rt.conns.register(context.Background(), &trackedConn{service: "photos", att: newAttestation(noProfile, time.Now())})
	defer done()
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	req.RemoteAddr = "100.64.0.9:1234"
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, req)
	if served || rec.Code != http.StatusForbidden {
		t.Fatalf("cached WhoIs without a profile: status %d served=%v, want 403", rec.Code, served)
	}
}

// The gateway route is an admission point too: a freeze of the app refuses
// its gateway requests before any people or rule check, and lifting it
// restores the previous decision.
func TestGatewayRouteAdmissionHonorsBlocks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ConfigDirEnv, dir)
	t.Setenv("TSLINK_DISABLE_KEYRING", "1")
	path := filepath.Join(dir, "registry.json")
	if err := registry.SetPortal(path, &registry.PortalConfig{Enabled: true, Hostname: "home", Owner: "owner@example.com", Gateway: &registry.GatewayConfig{Enabled: true, Ports: registry.DefaultGatewayPorts()}}); err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "backend") }))
	defer backend.Close()
	if _, err := registry.Add(path, registry.Service{Name: "photos", Type: registry.TypeProxy, Target: backend.URL, PortalOnly: true}); err != nil {
		t.Fatal(err)
	}
	reg, err := registry.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	who := &switchableWhoIs{}
	who.set("owner@example.com", "nOWNER", "owner-laptop")
	rt := newCallerRuntime()
	gate := &gatewayGate{path: path, svc: reg.Services[0], lc: who.client(), now: time.Now, authority: "home.tailnet.ts.net:8443", expire: registry.TryExpirePeople, callers: rt}
	proxy, err := NewProxyHandlerWithOptions(backend.URL, nil, ProxyOptions{Gateway: &GatewayProxyOptions{Authority: func() string { return gate.authority }, App: "photos"}})
	if err != nil {
		t.Fatal(err)
	}
	h := gate.handler(proxy)
	serve := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "100.64.0.9:41000"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	before := serve()
	now := time.Now()
	rt.applyPolicy(&registry.Registry{Blocks: []registry.Block{{ID: "b_g", Kind: registry.BlockKindFreeze, Scope: registry.BlockScope{Apps: []string{"photos"}}, Reason: "pause", By: "o", Revision: 1, CreatedAt: now}}}, now)
	frozen := serve()
	if frozen.Code != http.StatusForbidden || !strings.Contains(frozen.Body.String(), "paused by its owner") || strings.Contains(frozen.Body.String(), "backend") {
		t.Fatalf("frozen gateway route: %d %q", frozen.Code, frozen.Body.String())
	}
	rt.applyPolicy(&registry.Registry{}, now)
	if after := serve(); after.Code != before.Code {
		t.Fatalf("after unblock %d, before the freeze %d", after.Code, before.Code)
	}
}

// A cached identity never spares an entry from a tag isolate on its app,
// even when its (possibly stale) tags do not name the isolated tag; a fresh
// attestation is decided by its tags; node isolates are exact either way.
func TestCachedAttestationNeverSparesAnEntryFromATagIsolate(t *testing.T) {
	now := time.Date(2030, 4, 7, 0, 0, 0, 0, time.UTC)
	who := &apitype.WhoIsResponse{UserProfile: &tailcfg.UserProfile{LoginName: "a"}, Node: &tailcfg.Node{StableID: "n1"}}
	fresh, cached := newAttestation(who, now), cachedAttestation(who)
	for _, tc := range []struct {
		principal         string
		freshCut, cachedC bool
	}{
		{"tag:agent-x", false, true},
		{"node:n2", false, false},
		{"node:n1", true, true},
	} {
		p := installedPolicyOf(isolateApp("app", tc.principal, 1, now))
		if got := p.decide(trackedConn{service: "app", att: fresh}, now).Reason != ""; got != tc.freshCut {
			t.Fatalf("%s fresh: cut=%v", tc.principal, got)
		}
		if got := p.decide(trackedConn{service: "app", att: cached}, now).Reason != ""; got != tc.cachedC {
			t.Fatalf("%s cached: cut=%v", tc.principal, got)
		}
		if p.decide(trackedConn{service: "other", att: cached}, now).Reason != "" {
			t.Fatalf("%s: isolate of app cut another app", tc.principal)
		}
	}
	ctx, done := newCallerRuntime().conns.register(context.Background(), &trackedConn{service: "app", att: cached})
	defer done()
	if _, ok := admissionWhois(ctx); ok {
		t.Fatal("a cached identity was handed to an authorization check")
	}
}

// The TCP admission point refuses a connection the installed policy blocks
// before the backend is ever dialed.
func TestTCPAcceptRefusedByAFreezeNeverDialsTheBackend(t *testing.T) {
	back, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	var dials atomic.Int64
	go func() {
		for {
			c, err := back.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			c.Close()
		}
	}()
	rt := newCallerRuntime()
	now := time.Now()
	rt.applyPolicy(&registry.Registry{Blocks: []registry.Block{{ID: "b_t", Kind: registry.BlockKindFreeze, Scope: registry.BlockScope{Apps: []string{"tcpapp"}}, Reason: "pause", By: "o", Revision: 1, CreatedAt: now}}}, now)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), tcpAccessKey{}, &tcpAccessOptions{now: time.Now, policy: rt}))
	defer cancel()
	go serveTCP(ctx, ln, back.Addr().String(), "tcpapp")
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("frozen TCP service served the connection")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("frozen TCP service kept the connection open")
	}
	time.Sleep(100 * time.Millisecond)
	if n := dials.Load(); n != 0 {
		t.Fatalf("backend dialed %d times for a refused connection", n)
	}
}

// The app node's handler chain carries the admission point: a freeze
// installed on the server's runtime refuses requests on a started node.
func TestStartedAppNodeEnforcesBlocks(t *testing.T) {
	served := 0
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { served++ }))
	defer backend.Close()
	client, _ := countingWhoIsClient(t, whoIsUser("alice@example.com", "alice-laptop"), nil)
	s, handler := startHTTPNodeServer(t, &fakeTSNetServer{localClient: client}, registry.Service{Name: "app", Type: registry.TypeProxy, Target: backend.URL})
	if rec := getRequest(t, handler, "100.64.0.1:1234"); rec.Code != http.StatusOK || served != 1 {
		t.Fatalf("before freeze: %d served=%d", rec.Code, served)
	}
	now := time.Now()
	s.callerRuntime().applyPolicy(&registry.Registry{Blocks: []registry.Block{{ID: "b_n", Kind: registry.BlockKindFreeze, Scope: registry.BlockScope{Apps: []string{"app"}}, Reason: "pause", By: "o", Revision: 1, CreatedAt: now}}}, now)
	if rec := getRequest(t, handler, "100.64.0.1:1234"); rec.Code != http.StatusForbidden || served != 1 {
		t.Fatalf("after freeze: %d served=%d", rec.Code, served)
	}
}

func startHTTPNodeServer(t *testing.T, fake *fakeTSNetServer, svc registry.Service) (*Server, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ConfigDirEnv, dir)
	t.Setenv("TSLINK_DISABLE_KEYRING", "1")
	path, err := registryPathFn()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Add(path, svc); err != nil {
		t.Fatal(err)
	}
	s, err := New("key", "")
	if err != nil {
		t.Fatal(err)
	}
	s.accessWriter = legacyAccessCapture{}
	oldNew := newTSNetServerFn
	newTSNetServerFn = func(registry.Service, string, string, string) tsnetServer { return fake }
	t.Cleanup(func() { newTSNetServerFn = oldNew })
	if err := s.startNodeLocked(t.Context(), svc); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.stopNodeLocked(svc.Name) })
	return s, s.nodes[svc.Name].httpSrv.Handler
}

// N6 on the health path: no probe dials a port the deny list refuses.
func TestHealthMonitorNeverDialsADeniedPort(t *testing.T) {
	s, dir := healthTestServer(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var accepted atomic.Int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	path := filepath.Join(dir, "registry.json")
	for _, typ := range []string{"tcp", "proxy"} {
		target := fmt.Sprintf("127.0.0.1:%d", port)
		if typ == "proxy" {
			target = "http://" + target
		}
		raw := fmt.Sprintf(`{"schema_version":4,"services":[{"name":"svc","type":%q,"target":%q}],"policy":{"policy_revision":1,"upstream_deny_ports":[%d]}}`, typ, target, port)
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		reg, issues, err := registry.LoadForRuntime(path)
		if err != nil || len(issues) != 1 {
			t.Fatalf("%s: load = %v, issues %v", typ, err, issues)
		}
		s.callerRuntime().applyPolicy(reg, time.Now())
		s.mu.Lock()
		s.serviceFailures = map[string]runtimesnapshot.ServiceState{"svc": serviceIssueFailure(issues[0])}
		s.mu.Unlock()
		accepted.Store(0)
		r := health.NewRecorder(filepath.Join(dir, health.StateFile+"-"+typ), health.NotifierConfig{})
		s.healthCycle(context.Background(), r, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), health.Probe)
		time.Sleep(200 * time.Millisecond)
		if n := accepted.Load(); n != 0 {
			t.Fatalf("%s: health monitor made %d connection(s) to the denied port", typ, n)
		}
	}
}
