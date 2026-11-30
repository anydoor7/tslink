package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/accesslog"
	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/config"
	"github.com/anydoor7/tslink/internal/registry"
)

// The gateway entry path enforces the same caller policy as the app's own
// node, admits machine callers a rule names at the connection gate, and
// injects identity headers only for a local upstream.
func TestCallerGateOnGatewayRoute(t *testing.T) {
	for _, remote := range []bool{false, true} {
		name := "local upstream"
		if remote {
			name = "remote upstream"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(config.ConfigDirEnv, dir)
			t.Setenv("TSLINK_DISABLE_KEYRING", "1")
			path := filepath.Join(dir, "registry.json")
			if err := registry.SetPortal(path, &registry.PortalConfig{Enabled: true, Hostname: "home", Owner: "owner@example.com", Gateway: &registry.GatewayConfig{Enabled: true, Ports: registry.DefaultGatewayPorts()}}); err != nil {
				t.Fatal(err)
			}
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(echoed{Path: r.URL.EscapedPath(), Method: r.Method, Headers: r.Header})
			}))
			defer backend.Close()
			if _, err := registry.Add(path, registry.Service{Name: "photos", Type: registry.TypeProxy, Target: backend.URL, PortalOnly: true}); err != nil {
				t.Fatal(err)
			}
			if _, err := registry.SetCallersContext(context.Background(), path, "photos", []callerpolicy.Rule{
				{Principal: "tag:agent", Methods: []string{"GET"}, PathPrefixes: []string{"/api/"}},
				{Principal: "node:nOWNER", Methods: []string{"GET"}, PathPrefixes: []string{"/status"}},
			}, false, callerT0, nil); err != nil {
				t.Fatal(err)
			}
			reg, err := registry.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			svc := reg.Services[0]
			who := &switchableWhoIs{}
			rt := newCallerRuntime()
			clock := func() time.Time { return callerT0 }
			gate := &gatewayGate{path: path, svc: svc, lc: who.client(), now: clock, authority: "home.tailnet.ts.net:8443", expire: registry.TryExpirePeople, callers: rt}
			proxy, err := NewProxyHandlerWithOptions(backend.URL, nil, ProxyOptions{Gateway: &GatewayProxyOptions{Authority: func() string { return gate.authority }, App: "photos", Remote: remote}})
			if err != nil {
				t.Fatal(err)
			}
			events := &callerEvents{}
			h := AccessEventMiddleware(svc, accesslog.Options{}, events, nil, clock, gate.handler(proxy))
			serve := func(method, target string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, target, nil)
				r.RemoteAddr = "100.64.0.9:41000"
				r.Header.Set("X-TSLink-Caller-Tags", "tag:admin")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w
			}

			who.set("tagged-devices", "nA", "agent-1", "tag:agent")
			if !gate.admit(context.Background(), "100.64.0.9:41000") {
				t.Fatal("connection gate dropped a machine a rule names")
			}
			e := echo(t, serve("GET", "/api/x"))
			if remote {
				if e.Headers.Get("X-Tslink-Caller-Kind") != "" || e.Headers.Get("X-Tslink-Caller-Tags") != "" {
					t.Fatalf("identity headers sent to a remote upstream: %v", e.Headers)
				}
			} else if e.Headers.Get("X-Tslink-Caller-Kind") != "machine" || e.Headers.Get("X-Tslink-Caller-Tags") != "tag:agent" {
				t.Fatalf("local upstream headers: %v", e.Headers)
			}
			if w := serve("POST", "/api/x"); w.Code != 403 || errorCode(t, w) != "method_not_allowed" {
				t.Fatalf("POST got %d %s", w.Code, w.Body.String())
			}
			if w := serve("GET", "/api/%2e%2e/admin"); w.Code != 400 || errorCode(t, w) != "path_noncanonical" {
				t.Fatalf("noncanonical got %d %s", w.Code, w.Body.String())
			}

			who.set("tagged-devices", "nB", "stranger", "tag:stranger")
			if gate.admit(context.Background(), "100.64.0.9:41000") {
				t.Fatal("connection gate admitted a machine no rule names")
			}

			// The owner's own node, named by a rule, is a machine: confined to
			// its rule on this app, though still admitted as owner elsewhere.
			who.set("owner@example.com", "nOWNER", "owner-mac")
			echo(t, serve("GET", "/status"))
			if w := serve("GET", "/api/x"); w.Code != 403 || errorCode(t, w) != "path_not_allowed" {
				t.Fatalf("owner node outside its rule got %d %s", w.Code, w.Body.String())
			}
			// The owner on another device is a person: the people decision.
			who.set("owner@example.com", "nPHONE", "owner-phone")
			echo(t, serve("DELETE", "/anything"))
		})
	}
}
