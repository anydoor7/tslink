package server

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/accesslog"
	"github.com/anydoor7/tslink/internal/registry"
	"github.com/anydoor7/tslink/internal/testwait"
	"github.com/coder/websocket"
)

type tailnetH2Chain struct {
	addr     string
	certPool *tls.Config
	limited  *limitedListener
	srv      *http.Server
	timers   *fakeTimers
}

// startTailnetH2Chain assembles the production outer-TLS listener stack used by
// app nodes: newHelloTrackingTLSListener(raw, newTailnetTLSConfig(...)) ->
// limitedListener -> configureAccessHTTP + configureServiceHTTP -> Serve.
func startTailnetH2Chain(t *testing.T, svc registry.Service, handler http.Handler, cap int) *tailnetH2Chain {
	t.Helper()
	certSrv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(certSrv.Close)
	leafCert := certSrv.TLS.Certificates[0]
	tlsCfg := newTailnetTLSConfig(func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		return &leafCert, nil
	})
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tracked := newHelloTrackingTLSListener(raw, tlsCfg)
	limited := newLimitedListener(tracked, cap, "http", svc.Name, nil).(*limitedListener)
	timers := &fakeTimers{}
	limited.handshakes = newTestMonitor(timers)

	wrapped := AccessEventMiddleware(svc, accesslog.Options{}, nil, nil, serverNowFn, RequestLimitsMiddleware(svc, nil, handler))
	srv := newHTTPServerFn(wrapped)
	configureAccessHTTP(srv)
	ln := configureServiceHTTP(srv, svc, limited, nil)

	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
		if err := <-done; err != nil && !errors.Is(err, http.ErrServerClosed) && !isClosedListenerError(err) {
			t.Errorf("Serve() unexpected error: %v", err)
		}
	})
	return &tailnetH2Chain{
		addr:     raw.Addr().String(),
		certPool: certSrv.Client().Transport.(*http.Transport).TLSClientConfig.Clone(),
		limited:  limited,
		srv:      srv,
		timers:   timers,
	}
}

func (c *tailnetH2Chain) newTransport(forceH2 bool, disableCompression bool) *http.Transport {
	return &http.Transport{
		TLSClientConfig:    c.certPool.Clone(),
		ForceAttemptHTTP2:  forceH2,
		DisableCompression: disableCompression,
	}
}

// TestListenTLSUsesTailnetTLSConfig pins the production wiring in
// helloTrackingServer.ListenTLS so removing NextProtos or bypassing
// newTailnetTLSConfig fails immediately.
func TestListenTLSUsesTailnetTLSConfig(t *testing.T) {
	cfg1 := newTailnetTLSConfig(nil)
	want := []string{"h2", "http/1.1"}
	if !slices.Equal(cfg1.NextProtos, want) {
		t.Fatalf("newTailnetTLSConfig().NextProtos = %v, want %v", cfg1.NextProtos, want)
	}
	// Mutating one returned config must not poison subsequent calls.
	cfg1.NextProtos[0] = "mutated"
	cfg2 := newTailnetTLSConfig(nil)
	if !slices.Equal(cfg2.NextProtos, want) {
		t.Fatalf("second newTailnetTLSConfig().NextProtos = %v after caller mutation, want %v", cfg2.NextProtos, want)
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "server.go", nil, 0)
	if err != nil {
		t.Fatalf("parse server.go: %v", err)
	}
	var listenMethod *ast.FuncDecl
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "ListenTLS" || fn.Recv == nil || len(fn.Recv.List) != 1 {
			continue
		}
		if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok {
			if id, ok := star.X.(*ast.Ident); ok && id.Name == "helloTrackingServer" {
				listenMethod = fn
				break
			}
		}
	}
	if listenMethod == nil {
		t.Fatal("helloTrackingServer.ListenTLS not found in server.go")
	}
	usedHelper := false
	ast.Inspect(listenMethod.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "newHelloTrackingTLSListener" && len(call.Args) == 2 {
			if innerCall, ok := call.Args[1].(*ast.CallExpr); ok {
				if innerID, ok := innerCall.Fun.(*ast.Ident); ok && innerID.Name == "newTailnetTLSConfig" {
					usedHelper = true
				}
			}
		}
		return true
	})
	if !usedHelper {
		t.Fatal("helloTrackingServer.ListenTLS must pass newTailnetTLSConfig(...) into newHelloTrackingTLSListener")
	}
}

func TestTailnetTLSHTTP2NegotiationAndMultiplexing(t *testing.T) {
	t.Run("h2_negotiated_and_multiplexed", func(t *testing.T) {
		const streams = 4
		arrived := make(chan struct{}, streams)
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()

		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			arrived <- struct{}{}
			select {
			case <-release:
				w.Header().Set("Content-Type", "text/plain")
				_, _ = io.WriteString(w, "ok:"+r.URL.Path)
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(backend.Close)

		proxy, err := NewProxyHandler(backend.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Cap=1 enforces a single underlying TLS connection: only genuine HTTP/2
		// stream multiplexing can hold 4 concurrent in-flight requests at once.
		svc := registry.Service{Name: "h2-mux", Type: registry.TypeProxy}
		chain := startTailnetH2Chain(t, svc, proxy, 1)

		tr := chain.newTransport(true, true)
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: testwait.Budget(t)}

		// Warm up the single H2 connection first so all 4 concurrent streams
		// reuse it instead of racing concurrent TCP dials against cap=1.
		warmErr := make(chan error, 1)
		go func() {
			resp, err := client.Get("https://" + chain.addr + "/warm")
			if err != nil {
				warmErr <- err
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.ProtoMajor != 2 || resp.TLS == nil || resp.TLS.NegotiatedProtocol != "h2" {
				warmErr <- fmt.Errorf("warm response proto=%s alpn=%q, want HTTP/2 h2", resp.Proto, negotiatedProto(resp.TLS))
				return
			}
			warmErr <- nil
		}()
		select {
		case <-arrived:
			unblock()
		case <-time.After(testwait.Budget(t)):
			t.Fatal("warmup request did not reach backend")
		}
		if err := <-warmErr; err != nil {
			t.Fatal(err)
		}

		// Reset barrier for 4 simultaneous multiplexed streams on the same H2 conn.
		release = make(chan struct{})
		releaseOnce = sync.Once{}
		unblock = func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()

		errs := make(chan error, streams)
		for i := range streams {
			go func(idx int) {
				path := fmt.Sprintf("/stream-%d", idx)
				resp, err := client.Get("https://" + chain.addr + path)
				if err != nil {
					errs <- err
					return
				}
				body, readErr := io.ReadAll(resp.Body)
				resp.Body.Close()
				if readErr != nil {
					errs <- readErr
					return
				}
				if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 || negotiatedProto(resp.TLS) != "h2" {
					errs <- fmt.Errorf("stream %d: status=%d proto=%s alpn=%q", idx, resp.StatusCode, resp.Proto, negotiatedProto(resp.TLS))
					return
				}
				if string(body) != "ok:"+path {
					errs <- fmt.Errorf("stream %d: body=%q, want %q", idx, string(body), "ok:"+path)
					return
				}
				errs <- nil
			}(i)
		}

		deadline := time.After(testwait.Budget(t))
		for i := range streams {
			select {
			case <-arrived:
			case <-deadline:
				unblock()
				t.Fatalf("only %d/%d concurrent streams reached backend over single cap=1 connection", i, streams)
			}
		}
		if got := len(chain.limited.sem); got != 1 {
			unblock()
			t.Fatalf("active connection slots during 4 concurrent H2 streams = %d, want 1", got)
		}
		unblock()
		for range streams {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}

		if got := chain.limited.handshakes.Succeeded.Load(); got != 1 {
			t.Fatalf("handshakeMonitor.Succeeded = %d, want 1 for reused H2 connection", got)
		}
		uploadRelease(t, chain.limited, tr)
	})

	t.Run("http1_fallback_and_no_alpn", func(t *testing.T) {
		svc := registry.Service{Name: "h1-fallback", Type: registry.TypeProxy}
		chain := startTailnetH2Chain(t, svc, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}), 4)

		for _, tc := range []struct {
			name       string
			nextProtos []string
			wantALPN   string
		}{
			{name: "explicit_http11", nextProtos: []string{"http/1.1"}, wantALPN: "http/1.1"},
			{name: "no_alpn_extension", nextProtos: nil, wantALPN: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tlsCfg := chain.certPool.Clone()
				tlsCfg.NextProtos = tc.nextProtos
				tr := &http.Transport{
					TLSClientConfig:   tlsCfg,
					ForceAttemptHTTP2: false,
					TLSNextProto:      map[string]func(string, *tls.Conn) http.RoundTripper{},
				}
				defer tr.CloseIdleConnections()
				resp, err := (&http.Client{Transport: tr, Timeout: testwait.Budget(t)}).Get("https://" + chain.addr + "/")
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusNoContent || resp.ProtoMajor != 1 {
					t.Fatalf("response status=%d proto=%s, want 204 HTTP/1.1", resp.StatusCode, resp.Proto)
				}
				if got := negotiatedProto(resp.TLS); got != tc.wantALPN {
					t.Fatalf("NegotiatedProtocol = %q, want %q", got, tc.wantALPN)
				}
				uploadRelease(t, chain.limited, tr)
			})
		}
	})

	t.Run("hello_tracking_still_splits_timeouts", func(t *testing.T) {
		old := slog.Default()
		logs := installCaptureLogger()
		t.Cleanup(func() { slog.SetDefault(old) })

		svc := registry.Service{
			Name:          "h2-hello-split",
			Type:          registry.TypeProxy,
			RequestLimits: &registry.RequestLimits{HeaderTimeout: "1s"},
		}
		chain := startTailnetH2Chain(t, svc, http.NotFoundHandler(), 4)

		c1, err := net.Dial("tcp", chain.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c1.Close()
		waitHandshakeCond(t, func() bool { return chain.limited.handshakes.Failed.Load() == 1 })
		r1 := singleFailedRecord(t, logs, chain.timers)
		if r1["first_class"] != handshakeClassTimeoutBeforeHello {
			t.Fatalf("silent client class = %v, want %s", r1["first_class"], handshakeClassTimeoutBeforeHello)
		}

		c2, err := net.Dial("tcp", chain.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c2.Close()
		if _, err := c2.Write(captureClientHello(t)); err != nil {
			t.Fatal(err)
		}
		waitHandshakeCond(t, func() bool { return chain.limited.handshakes.Failed.Load() == 2 })
		chain.timers.fireAll()
		recs := logs.byCode("tls.handshake.failed")
		if len(recs) < 2 || recs[len(recs)-1]["first_class"] != handshakeClassTimeoutAfterHello {
			t.Fatalf("post-hello silence record = %#v, want %s", recs, handshakeClassTimeoutAfterHello)
		}
	})
}

func TestTailnetTLSHTTP2WithProxyGzip(t *testing.T) {
	largeJSON := `{"items":[` + strings.Repeat(`{"symbol":"AAPL","price":215.5,"sector":"Technology"},`, 40) + `{"symbol":"MSFT","price":450.0}]}`
	smallJSON := `{"ok":true}`
	precompressedPlain := strings.Repeat("upstream-precompressed-payload-", 40)
	var precompressedBuf bytes.Buffer
	gzw := gzip.NewWriter(&precompressedBuf)
	_, _ = io.WriteString(gzw, precompressedPlain)
	_ = gzw.Close()
	precompressedBytes := precompressedBuf.Bytes()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"h2-strong-etag"`)
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(largeJSON)))
			_, _ = io.WriteString(w, largeJSON)
		case "/small":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", strconv.Itoa(len(smallJSON)))
			_, _ = io.WriteString(w, smallJSON)
		case "/precompressed":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", strconv.Itoa(len(precompressedBytes)))
			_, _ = w.Write(precompressedBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(backend.Close)

	proxy, err := NewProxyHandler(backend.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := registry.Service{Name: "h2-gzip", Type: registry.TypeProxy}
	chain := startTailnetH2Chain(t, svc, proxy, 4)

	tr := chain.newTransport(true, true)
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: testwait.Budget(t)}

	t.Run("compresses_large_json_over_h2", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "https://"+chain.addr+"/large", nil)
		req.Header.Set("Accept-Encoding", "gzip, deflate")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.ProtoMajor != 2 || negotiatedProto(resp.TLS) != "h2" {
			t.Fatalf("proto=%s alpn=%q, want HTTP/2 h2", resp.Proto, negotiatedProto(resp.TLS))
		}
		if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", got)
		}
		if !headerHasToken(resp.Header, "Vary", "Accept-Encoding") {
			t.Fatalf("Vary = %q, want Accept-Encoding", resp.Header.Values("Vary"))
		}
		if got := resp.Header.Get("ETag"); got != `W/"h2-strong-etag"` {
			t.Fatalf("ETag = %q, want weakened ETag", got)
		}
		if got := resp.Header.Get("Accept-Ranges"); got != "" {
			t.Fatalf("Accept-Ranges = %q, want empty", got)
		}
		if got := resp.Header.Get("Content-Length"); got == strconv.Itoa(len(largeJSON)) {
			t.Fatalf("stale uncompressed Content-Length %q leaked over HTTP/2", got)
		}
		if plain := string(gunzipAll(t, raw)); plain != largeJSON {
			t.Fatalf("gunzipped body mismatch: len=%d, want %d", len(plain), len(largeJSON))
		}
	})

	t.Run("skips_small_and_q0_and_precompressed_over_h2", func(t *testing.T) {
		reqSmall, _ := http.NewRequest(http.MethodGet, "https://"+chain.addr+"/small", nil)
		reqSmall.Header.Set("Accept-Encoding", "gzip")
		respSmall, err := client.Do(reqSmall)
		if err != nil {
			t.Fatal(err)
		}
		bodySmall, _ := io.ReadAll(respSmall.Body)
		respSmall.Body.Close()
		if respSmall.ProtoMajor != 2 || respSmall.Header.Get("Content-Encoding") != "" || string(bodySmall) != smallJSON {
			t.Fatalf("small: proto=%s ce=%q body=%q", respSmall.Proto, respSmall.Header.Get("Content-Encoding"), string(bodySmall))
		}

		reqQ0, _ := http.NewRequest(http.MethodGet, "https://"+chain.addr+"/large", nil)
		reqQ0.Header.Set("Accept-Encoding", "gzip;q=0")
		respQ0, err := client.Do(reqQ0)
		if err != nil {
			t.Fatal(err)
		}
		bodyQ0, _ := io.ReadAll(respQ0.Body)
		respQ0.Body.Close()
		if respQ0.ProtoMajor != 2 || respQ0.Header.Get("Content-Encoding") != "" || string(bodyQ0) != largeJSON {
			t.Fatalf("q=0: proto=%s ce=%q len=%d", respQ0.Proto, respQ0.Header.Get("Content-Encoding"), len(bodyQ0))
		}

		reqPre, _ := http.NewRequest(http.MethodGet, "https://"+chain.addr+"/precompressed", nil)
		reqPre.Header.Set("Accept-Encoding", "gzip")
		respPre, err := client.Do(reqPre)
		if err != nil {
			t.Fatal(err)
		}
		bodyPre, _ := io.ReadAll(respPre.Body)
		respPre.Body.Close()
		if respPre.ProtoMajor != 2 || respPre.Header.Get("Content-Encoding") != "gzip" {
			t.Fatalf("precompressed: proto=%s ce=%q", respPre.Proto, respPre.Header.Get("Content-Encoding"))
		}
		if plain := string(gunzipAll(t, bodyPre)); plain != precompressedPlain {
			t.Fatalf("precompressed body double-gzipped or corrupted: len=%d, want %d", len(plain), len(precompressedPlain))
		}
	})

	uploadRelease(t, chain.limited, tr)
}

func TestTailnetTLSHTTP2SSEStreaming(t *testing.T) {
	sendSecond := make(chan struct{})
	backendDone := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(backendDone)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		flusher := w.(http.Flusher)
		_, _ = io.WriteString(w, "event: tick\ndata: first\n\n")
		flusher.Flush()
		select {
		case <-sendSecond:
			_, _ = io.WriteString(w, "event: tick\ndata: second\n\n")
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
		<-r.Context().Done()
	}))
	t.Cleanup(backend.Close)

	proxy, err := NewProxyHandler(backend.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := registry.Service{Name: "h2-sse", Type: registry.TypeProxy}
	chain := startTailnetH2Chain(t, svc, proxy, 4)

	tr := chain.newTransport(true, true)
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Budget(t))
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+chain.addr+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.ProtoMajor != 2 || negotiatedProto(resp.TLS) != "h2" {
		resp.Body.Close()
		t.Fatalf("SSE proto=%s alpn=%q, want HTTP/2 h2", resp.Proto, negotiatedProto(resp.TLS))
	}
	if ce := resp.Header.Get("Content-Encoding"); ce != "" {
		resp.Body.Close()
		t.Fatalf("SSE Content-Encoding = %q, want empty (uncompressed passthrough)", ce)
	}

	reader := bufio.NewReader(resp.Body)
	readEvent := func(wantData string) {
		t.Helper()
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatalf("reading SSE frame %q: %v", wantData, err)
			}
			if strings.TrimSpace(line) == "data: "+wantData {
				return
			}
		}
	}
	// First frame must arrive immediately without waiting for 512B gzip probe or EOF.
	readEvent("first")
	close(sendSecond)
	readEvent("second")

	cancel()
	resp.Body.Close()
	select {
	case <-backendDone:
	case <-time.After(testwait.Budget(t)):
		t.Fatal("canceling HTTP/2 SSE stream did not propagate to backend")
	}
	uploadRelease(t, chain.limited, tr)
}

func TestTailnetTLSWebSocketFallbackOverHTTP1(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		typ, msg, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		if err := conn.Write(r.Context(), typ, append([]byte("echo:"), msg...)); err != nil {
			return
		}
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	}))
	t.Cleanup(backend.Close)

	proxy, err := NewProxyHandler(backend.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := registry.Service{Name: "h2-ws", Type: registry.TypeProxy}
	chain := startTailnetH2Chain(t, svc, proxy, 4)

	// WebSocket clients negotiate HTTP/1.1 against the same h2+http/1.1 TLS listener,
	// both with ForceAttemptHTTP2 disabled and with a default H2-capable Transport.
	for _, tc := range []struct {
		name    string
		forceH2 bool
	}{
		{name: "http1_transport", forceH2: false},
		{name: "h2_capable_transport", forceH2: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := chain.newTransport(tc.forceH2, true)
			defer tr.CloseIdleConnections()
			ctx, cancel := context.WithTimeout(context.Background(), testwait.Budget(t))
			defer cancel()

			ws, resp, err := websocket.Dial(ctx, "wss://"+chain.addr+"/ws", &websocket.DialOptions{
				HTTPClient: &http.Client{Transport: tr},
			})
			if err != nil {
				t.Fatalf("websocket.Dial() error = %v", err)
			}
			if resp.StatusCode != http.StatusSwitchingProtocols || resp.ProtoMajor != 1 {
				t.Fatalf("websocket handshake status=%d proto=%s, want 101 HTTP/1.1", resp.StatusCode, resp.Proto)
			}
			if err := ws.Write(ctx, websocket.MessageText, []byte("ping-h2-listener")); err != nil {
				t.Fatal(err)
			}
			_, got, err := ws.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != "echo:ping-h2-listener" {
				t.Fatalf("websocket echo = %q, want %q", string(got), "echo:ping-h2-listener")
			}
			_ = ws.Close(websocket.StatusNormalClosure, "")
			uploadRelease(t, chain.limited, tr)
		})
	}
}

func TestTailnetTLSHTTP2GatewayAndMCPPaths(t *testing.T) {
	t.Run("gateway_route_chain", func(t *testing.T) {
		certSrv := httptest.NewTLSServer(http.NotFoundHandler())
		t.Cleanup(certSrv.Close)
		leafCert := certSrv.TLS.Certificates[0]
		raw, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		svc := registry.Service{Name: "gw-h2", Type: registry.TypeProxy}
		// Mirror gateway_node.go:311-357 (&http.Server + limitedListener + configureServiceHTTP).
		ln := newHelloTrackingTLSListener(raw, newTailnetTLSConfig(func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return &leafCert, nil
		}))
		limited := newLimitedListener(ln, 4, "http", svc.Name, nil).(*limitedListener)
		srv := &http.Server{
			Handler:        RequestLimitsMiddleware(svc, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })),
			MaxHeaderBytes: httpMaxHeaderBytes,
		}
		ln = configureServiceHTTP(srv, svc, limited, nil)
		done := make(chan error, 1)
		go func() { done <- srv.Serve(ln) }()
		t.Cleanup(func() {
			_ = srv.Close()
			_ = ln.Close()
			<-done
		})

		tr := &http.Transport{
			TLSClientConfig:   certSrv.Client().Transport.(*http.Transport).TLSClientConfig.Clone(),
			ForceAttemptHTTP2: true,
		}
		defer tr.CloseIdleConnections()
		resp, err := (&http.Client{Transport: tr, Timeout: testwait.Budget(t)}).Get("https://" + raw.Addr().String() + "/")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent || resp.ProtoMajor != 2 || negotiatedProto(resp.TLS) != "h2" {
			t.Fatalf("gateway route response: status=%d proto=%s alpn=%q, want 204 HTTP/2 h2", resp.StatusCode, resp.Proto, negotiatedProto(resp.TLS))
		}
		uploadRelease(t, limited, tr)
	})

	t.Run("mcp_controlplane_chain", func(t *testing.T) {
		certSrv := httptest.NewTLSServer(http.NotFoundHandler())
		t.Cleanup(certSrv.Close)
		leafCert := certSrv.TLS.Certificates[0]
		raw, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		// Mirror mcp_controlplane.go:250-261 (limitedListener directly into newHTTPServerFn,
		// without headerBudgetListener).
		ln := newHelloTrackingTLSListener(raw, newTailnetTLSConfig(func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return &leafCert, nil
		}))
		limited := newLimitedListener(ln, 4, "http", "mcp-h2", nil).(*limitedListener)
		var seenTLSProto string
		srv := newHTTPServerFn(ResourceBudgetMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.TLS != nil {
				seenTLSProto = r.TLS.NegotiatedProtocol
			}
			w.WriteHeader(http.StatusNoContent)
		})))
		done := make(chan error, 1)
		go func() { done <- srv.Serve(limited) }()
		t.Cleanup(func() {
			_ = srv.Close()
			_ = limited.Close()
			<-done
		})

		tr := &http.Transport{
			TLSClientConfig:   certSrv.Client().Transport.(*http.Transport).TLSClientConfig.Clone(),
			ForceAttemptHTTP2: true,
		}
		defer tr.CloseIdleConnections()
		resp, err := (&http.Client{Transport: tr, Timeout: testwait.Budget(t)}).Get("https://" + raw.Addr().String() + "/mcp")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent || resp.ProtoMajor != 2 || negotiatedProto(resp.TLS) != "h2" {
			t.Fatalf("mcp control plane response: status=%d proto=%s alpn=%q, want 204 HTTP/2 h2", resp.StatusCode, resp.Proto, negotiatedProto(resp.TLS))
		}
		if seenTLSProto != "h2" {
			t.Fatalf("handler r.TLS.NegotiatedProtocol = %q, want h2", seenTLSProto)
		}
		if got := limited.handshakes.Succeeded.Load(); got != 1 {
			t.Fatalf("mcp handshakeMonitor.Succeeded = %d, want 1", got)
		}
		uploadRelease(t, limited, tr)
	})
}

func TestTailnetTLSHTTP2RequestLimitsBodyCap(t *testing.T) {
	svc := registry.Service{
		Name:          "h2-limits",
		Type:          registry.TypeProxy,
		RequestLimits: &registry.RequestLimits{MaxBody: "1024B"},
	}
	chain := startTailnetH2Chain(t, svc, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}), 2)

	tr := chain.newTransport(true, true)
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: testwait.Budget(t)}

	resp, err := client.Post("https://"+chain.addr+"/upload", "application/octet-stream", bytes.NewReader(bytes.Repeat([]byte("a"), 2048)))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge || resp.ProtoMajor != 2 {
		t.Fatalf("oversized H2 upload: status=%d proto=%s, want 413 HTTP/2", resp.StatusCode, resp.Proto)
	}

	okResp, err := client.Post("https://"+chain.addr+"/upload", "application/octet-stream", bytes.NewReader(bytes.Repeat([]byte("b"), 256)))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, okResp.Body)
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusNoContent || okResp.ProtoMajor != 2 {
		t.Fatalf("subsequent H2 upload: status=%d proto=%s, want 204 HTTP/2", okResp.StatusCode, okResp.Proto)
	}
	uploadRelease(t, chain.limited, tr)
}

// TestTailnetTLSHTTP2MCPEventsSurvivesWriteTimeout proves that an idle MCP
// /events SSE stream over HTTP/2 outlives mcpEventsWriteTimeout without Go's
// HTTP/2 per-stream write timer resetting the stream with INTERNAL_ERROR, and
// continues delivering subsequent updates on the same stream.
func TestTailnetTLSHTTP2MCPEventsSurvivesWriteTimeout(t *testing.T) {
	oldWriteTimeout := mcpEventsWriteTimeout
	mcpEventsWriteTimeout = 200 * time.Millisecond
	t.Cleanup(func() { mcpEventsWriteTimeout = oldWriteTimeout })

	certSrv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(certSrv.Close)
	leafCert := certSrv.TLS.Certificates[0]
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	hub := newEventHub()
	cp := &MCPControlPlane{
		EventsSnapshot: func(context.Context) (any, error) {
			return map[string]string{"state": "ok"}, nil
		},
	}
	// Mirror mcp_controlplane.go:250-261 and newMCPControlPlaneHandler's
	// /events middleware chain (AccessLogMiddleware -> ResourceBudgetMiddleware ->
	// newMCPEventsHandler).
	mux := http.NewServeMux()
	mux.Handle(MCPEventsPath, ResourceBudgetMiddleware(newMCPEventsHandler(cp, hub)))
	handler := AccessLogMiddleware("tslink-mcp", nil, mux)

	ln := newHelloTrackingTLSListener(raw, newTailnetTLSConfig(func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		return &leafCert, nil
	}))
	limited := newLimitedListener(ln, 4, "http", "tslink-mcp", nil).(*limitedListener)
	srv := newHTTPServerFn(handler)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(limited) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = limited.Close()
		<-done
	})

	tr := &http.Transport{
		TLSClientConfig:    certSrv.Client().Transport.(*http.Transport).TLSClientConfig.Clone(),
		ForceAttemptHTTP2:  true,
		DisableCompression: true,
	}
	defer tr.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(context.Background(), testwait.Budget(t))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+raw.Addr().String()+MCPEventsPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 || negotiatedProto(resp.TLS) != "h2" {
		resp.Body.Close()
		t.Fatalf("MCP /events response: status=%d proto=%s alpn=%q, want 200 HTTP/2 h2", resp.StatusCode, resp.Proto, negotiatedProto(resp.TLS))
	}

	reader := bufio.NewReader(resp.Body)
	readEventName := func() string {
		t.Helper()
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatalf("reading MCP /events SSE frame over HTTP/2: %v", err)
			}
			if name, ok := strings.CutPrefix(strings.TrimSpace(line), "event: "); ok {
				return name
			}
		}
	}

	if got := readEventName(); got != MCPEventSnapshot {
		resp.Body.Close()
		t.Fatalf("first event = %q, want %q", got, MCPEventSnapshot)
	}
	// Sit idle for 3x mcpEventsWriteTimeout (600ms > 200ms). Without clearing
	// SetWriteDeadline after flush, Go's HTTP/2 stream timer fires at ~200ms
	// and tears down the stream with RST_STREAM (INTERNAL_ERROR).
	time.Sleep(600 * time.Millisecond)
	hub.publish()
	if got := readEventName(); got != MCPEventUpdate {
		resp.Body.Close()
		t.Fatalf("second event after idle > writeTimeout = %q, want %q", got, MCPEventUpdate)
	}

	cancel()
	resp.Body.Close()
	uploadRelease(t, limited, tr)
}

func negotiatedProto(cs *tls.ConnectionState) string {
	if cs == nil {
		return ""
	}
	return cs.NegotiatedProtocol
}
