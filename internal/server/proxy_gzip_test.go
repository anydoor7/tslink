package server

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/registry"
	"github.com/anydoor7/tslink/internal/testwait"
)

// rawHTTPClient disables Go's automatic Accept-Encoding injection and transparent
// decompression so tests observe the exact wire headers and compressed bytes.
func rawHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DisableCompression: true,
		},
	}
}

func gunzipAll(t *testing.T, compressed []byte) []byte {
	t.Helper()
	r, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatalf("gzip.NewReader() error = %v", err)
	}
	defer r.Close()
	plain, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("gunzip io.ReadAll() error = %v", err)
	}
	return plain
}

func TestProxyGzip_CompressesLargeTextAndMutatesHeaders(t *testing.T) {
	payload := "<!doctype html><html><body>" + strings.Repeat("<p>tslink transparent gzip compression payload line</p>\n", 80) + "</body></html>"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("ETag", `"strong-etag-123"`)
		w.Header().Set("Vary", "Origin")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(backend.Close)

	proxy, err := NewProxyHandler(backend.URL, nil)
	if err != nil {
		t.Fatalf("NewProxyHandler() error = %v", err)
	}
	front := httptest.NewServer(proxy)
	t.Cleanup(front.Close)

	req, err := http.NewRequest(http.MethodGet, front.URL+"/index.html", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "gzip, deflate")

	resp, err := rawHTTPClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rawBody, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want %q", got, "gzip")
	}
	// Proxy deletes the stale uncompressed Content-Length; net/http may either
	// omit it (chunked) or recompute the exact compressed wire length for small
	// compressed payloads. It must never keep the uncompressed length.
	if got := resp.Header.Get("Content-Length"); got != "" && got != strconv.Itoa(len(rawBody)) {
		t.Fatalf("Content-Length = %q, want empty or compressed len %d (uncompressed was %d)", got, len(rawBody), len(payload))
	}
	if got := resp.Header.Get("Content-Length"); got == strconv.Itoa(len(payload)) {
		t.Fatalf("stale uncompressed Content-Length %q was leaked", got)
	}
	if got := resp.Header.Get("ETag"); got != `W/"strong-etag-123"` {
		t.Fatalf("ETag = %q, want weakened %q", got, `W/"strong-etag-123"`)
	}
	if got := resp.Header.Get("Accept-Ranges"); got != "" {
		t.Fatalf("Accept-Ranges = %q, want removed", got)
	}
	varyJoined := strings.Join(resp.Header.Values("Vary"), ", ")
	if !strings.Contains(varyJoined, "Origin") || !strings.Contains(varyJoined, "Accept-Encoding") {
		t.Fatalf("Vary = %q, want Origin and Accept-Encoding", varyJoined)
	}
	if len(rawBody) >= len(payload)/3 {
		t.Fatalf("compressed size = %d vs raw %d, expected >=65%% reduction", len(rawBody), len(payload))
	}
	if plain := gunzipAll(t, rawBody); string(plain) != payload {
		t.Fatalf("gunzipped body mismatch: len=%d want=%d", len(plain), len(payload))
	}
}

func TestProxyGzip_AcceptEncodingNegotiation(t *testing.T) {
	payload := strings.Repeat(`{"key":"value","service":"tslink"}`+"\n", 40)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(backend.Close)

	proxy, err := NewProxyHandler(backend.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(proxy)
	t.Cleanup(front.Close)

	tests := []struct {
		name           string
		acceptEncoding []string
		wantGzip       bool
	}{
		{"none", nil, false},
		{"gzip", []string{"gzip"}, true},
		{"uppercase_gzip", []string{"GZIP, deflate"}, true},
		{"x_gzip", []string{"x-gzip"}, true},
		{"gzip_q0", []string{"gzip;q=0"}, false},
		{"gzip_q0_decimals", []string{"gzip;q=0.000"}, false},
		{"gzip_q0_with_wildcard", []string{"gzip;q=0, *;q=1"}, false},
		{"x_gzip_q0_with_wildcard", []string{"x-gzip;q=0, *"}, false},
		{"gzip_q0_5", []string{"br;q=1.0, gzip;q=0.5"}, true},
		{"wildcard_only", []string{"*"}, true},
		{"wildcard_q0", []string{"*;q=0"}, false},
		{"br_only", []string{"br, deflate"}, false},
		{"invalid_q", []string{"gzip;q=invalid"}, false},
		{"wildcard_with_invalid_gzip_q", []string{"*, gzip;q=invalid"}, false},
		{"wildcard_with_overlong_gzip_q0", []string{"*, gzip;q=0.0000"}, false},
		{"gzip_and_invalid_gzip_q", []string{"gzip, gzip;q=invalid"}, false},
		{"gzip_bare_q_no_equals", []string{"gzip;q"}, false},
		{"gzip_empty_param_only", []string{"gzip;"}, false},
		{"wildcard_with_invalid_wildcard_q", []string{"*, *;q=invalid"}, false},
		{"multi_header_accept", []string{"br", "gzip"}, true},
		{"multi_header_reject", []string{"*", "gzip;q=0"}, false},
	}

	client := rawHTTPClient()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, front.URL+"/api", nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range tt.acceptEncoding {
				req.Header.Add("Accept-Encoding", v)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			gotEnc := resp.Header.Get("Content-Encoding")
			if tt.wantGzip {
				if gotEnc != "gzip" {
					t.Fatalf("Content-Encoding = %q, want gzip", gotEnc)
				}
				if string(gunzipAll(t, body)) != payload {
					t.Fatal("decompressed body mismatch")
				}
			} else {
				if gotEnc != "" {
					t.Fatalf("Content-Encoding = %q, want empty", gotEnc)
				}
				if string(body) != payload {
					t.Fatal("uncompressed body mismatch")
				}
			}
		})
	}
}

func TestProxyGzip_SkipsIneligibleResponses(t *testing.T) {
	largeText := strings.Repeat("compressible text payload ", 60)
	smallText := strings.Repeat("a", 511)
	exactThresholdText := strings.Repeat("a", 512)
	// Fake pre-compressed payload (valid gzip bytes)
	var preCompressed bytes.Buffer
	gzw := gzip.NewWriter(&preCompressed)
	_, _ = gzw.Write([]byte(largeText))
	_ = gzw.Close()
	// PNG header + binary data > 512B
	pngBytes := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0x42, 0x00, 0xff, 0x7a}, 256)...)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/small":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("ETag", `"small-etag"`)
			_, _ = io.WriteString(w, smallText)
		case "/exact-512":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, exactThresholdText)
		case "/already-gzip":
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(preCompressed.Bytes())
		case "/already-br":
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Encoding", "br")
			_, _ = io.WriteString(w, largeText)
		case "/no-content":
			w.WriteHeader(http.StatusNoContent)
		case "/not-modified":
			w.Header().Set("ETag", `"unchanged"`)
			w.WriteHeader(http.StatusNotModified)
		case "/range":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Range", "bytes 0-599/1500")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, largeText[:600])
		case "/png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case "/no-ct-png":
			w.Header().Del("Content-Type")
			_, _ = w.Write(pngBytes)
		case "/no-ct-html":
			w.Header().Del("Content-Type")
			_, _ = io.WriteString(w, "<!doctype html><html><body>"+largeText+"</body></html>")
		case "/no-transform":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Cache-Control", "public, no-transform")
			_, _ = io.WriteString(w, largeText)
		case "/weak-etag":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `W/"already-weak"`)
			w.Header().Set("Vary", "Accept-Encoding")
			_, _ = io.WriteString(w, largeText)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(backend.Close)

	proxy, err := NewProxyHandler(backend.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(proxy)
	t.Cleanup(front.Close)
	client := rawHTTPClient()

	doReq := func(method, path string, extraHeaders map[string]string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, front.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept-Encoding", "gzip")
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return resp, body
	}

	t.Run("under_512B_passthrough", func(t *testing.T) {
		resp, body := doReq(http.MethodGet, "/small", nil)
		if resp.Header.Get("Content-Encoding") != "" {
			t.Fatalf("Content-Encoding = %q, want empty", resp.Header.Get("Content-Encoding"))
		}
		if string(body) != smallText {
			t.Fatalf("body len = %d, want %d", len(body), len(smallText))
		}
		if got := resp.Header.Get("ETag"); got != `"small-etag"` {
			t.Fatalf("small response ETag = %q, want strong ETag preserved", got)
		}
	})

	t.Run("exact_512B_compressed", func(t *testing.T) {
		resp, body := doReq(http.MethodGet, "/exact-512", nil)
		if resp.Header.Get("Content-Encoding") != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", resp.Header.Get("Content-Encoding"))
		}
		if string(gunzipAll(t, body)) != exactThresholdText {
			t.Fatal("exact 512B decompressed body mismatch")
		}
	})

	t.Run("upstream_already_gzip_no_double_compress", func(t *testing.T) {
		resp, body := doReq(http.MethodGet, "/already-gzip", nil)
		if resp.Header.Get("Content-Encoding") != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", resp.Header.Get("Content-Encoding"))
		}
		if !bytes.Equal(body, preCompressed.Bytes()) {
			t.Fatal("pre-compressed gzip payload was modified or double-compressed")
		}
		if string(gunzipAll(t, body)) != largeText {
			t.Fatal("single gunzip did not yield original text")
		}
	})

	t.Run("upstream_already_br_passthrough", func(t *testing.T) {
		resp, body := doReq(http.MethodGet, "/already-br", nil)
		if resp.Header.Get("Content-Encoding") != "br" {
			t.Fatalf("Content-Encoding = %q, want br", resp.Header.Get("Content-Encoding"))
		}
		if string(body) != largeText {
			t.Fatal("br payload was modified")
		}
	})

	t.Run("204_no_content", func(t *testing.T) {
		resp, body := doReq(http.MethodGet, "/no-content", nil)
		if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Content-Encoding") != "" || len(body) != 0 {
			t.Fatalf("204 response = status %d enc %q len %d", resp.StatusCode, resp.Header.Get("Content-Encoding"), len(body))
		}
	})

	t.Run("304_not_modified", func(t *testing.T) {
		resp, body := doReq(http.MethodGet, "/not-modified", nil)
		if resp.StatusCode != http.StatusNotModified || resp.Header.Get("Content-Encoding") != "" || len(body) != 0 {
			t.Fatalf("304 response = status %d enc %q len %d", resp.StatusCode, resp.Header.Get("Content-Encoding"), len(body))
		}
		if got := resp.Header.Get("ETag"); got != `"unchanged"` {
			t.Fatalf("304 ETag = %q, want preserved", got)
		}
	})

	t.Run("range_request_passthrough", func(t *testing.T) {
		resp, body := doReq(http.MethodGet, "/exact-512", map[string]string{"Range": "bytes=0-100"})
		if resp.Header.Get("Content-Encoding") != "" {
			t.Fatalf("Range request got Content-Encoding = %q, want empty", resp.Header.Get("Content-Encoding"))
		}
		if string(body) != exactThresholdText {
			t.Fatal("Range request body mismatch")
		}
	})

	t.Run("206_partial_content_passthrough", func(t *testing.T) {
		resp, body := doReq(http.MethodGet, "/range", nil)
		if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Encoding") != "" {
			t.Fatalf("206 response = status %d enc %q", resp.StatusCode, resp.Header.Get("Content-Encoding"))
		}
		if string(body) != largeText[:600] {
			t.Fatal("206 body mismatch")
		}
	})

	t.Run("head_request_passthrough", func(t *testing.T) {
		resp, body := doReq(http.MethodHead, "/exact-512", nil)
		if resp.Header.Get("Content-Encoding") != "" || len(body) != 0 {
			t.Fatalf("HEAD response = enc %q len %d", resp.Header.Get("Content-Encoding"), len(body))
		}
	})

	t.Run("binary_png_passthrough", func(t *testing.T) {
		resp, body := doReq(http.MethodGet, "/png", nil)
		if resp.Header.Get("Content-Encoding") != "" {
			t.Fatalf("PNG got Content-Encoding = %q, want empty", resp.Header.Get("Content-Encoding"))
		}
		if !bytes.Equal(body, pngBytes) {
			t.Fatal("PNG bytes corrupted")
		}
	})

	t.Run("sniffed_png_passthrough", func(t *testing.T) {
		resp, body := doReq(http.MethodGet, "/no-ct-png", nil)
		if resp.Header.Get("Content-Encoding") != "" {
			t.Fatalf("sniffed PNG got Content-Encoding = %q, want empty", resp.Header.Get("Content-Encoding"))
		}
		if !bytes.Equal(body, pngBytes) {
			t.Fatal("sniffed PNG bytes corrupted")
		}
	})

	t.Run("sniffed_html_compressed_with_detected_ct", func(t *testing.T) {
		resp, body := doReq(http.MethodGet, "/no-ct-html", nil)
		if resp.Header.Get("Content-Encoding") != "gzip" {
			t.Fatalf("sniffed HTML Content-Encoding = %q, want gzip", resp.Header.Get("Content-Encoding"))
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Fatalf("sniffed HTML Content-Type = %q, want text/html*", ct)
		}
		if got := string(gunzipAll(t, body)); !strings.HasPrefix(got, "<!doctype html>") {
			t.Fatalf("decompressed HTML mismatch: %q", got[:32])
		}
	})

	t.Run("cache_control_no_transform", func(t *testing.T) {
		resp, body := doReq(http.MethodGet, "/no-transform", nil)
		if resp.Header.Get("Content-Encoding") != "" || string(body) != largeText {
			t.Fatalf("no-transform violated: enc=%q", resp.Header.Get("Content-Encoding"))
		}
	})

	t.Run("weak_etag_and_vary_dedup", func(t *testing.T) {
		resp, body := doReq(http.MethodGet, "/weak-etag", nil)
		if resp.Header.Get("Content-Encoding") != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", resp.Header.Get("Content-Encoding"))
		}
		if got := resp.Header.Get("ETag"); got != `W/"already-weak"` {
			t.Fatalf("ETag = %q, want W/\"already-weak\" without double W/", got)
		}
		if vary := resp.Header.Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
			t.Fatalf("Vary = %v, want single Accept-Encoding", vary)
		}
		if string(gunzipAll(t, body)) != largeText {
			t.Fatal("decompressed body mismatch")
		}
	})
}

func TestProxyGzip_SSEAndWebSocketPreserved(t *testing.T) {
	t.Run("sse_streams_uncompressed_immediately", func(t *testing.T) {
		release := make(chan struct{})
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "event: snapshot\ndata: "+strings.Repeat("x", 1024)+"\n\n")
			w.(http.Flusher).Flush()
			<-release
			_, _ = io.WriteString(w, "event: done\ndata: ok\n\n")
			w.(http.Flusher).Flush()
		}))
		t.Cleanup(backend.Close)
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		proxy, err := NewProxyHandler(backend.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		front := httptest.NewServer(proxy)
		t.Cleanup(front.Close)

		req, err := http.NewRequest(http.MethodGet, front.URL+"/events", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept-Encoding", "gzip")
		client := rawHTTPClient()
		client.Timeout = testwait.Budget(t)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		if got := resp.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("SSE Content-Encoding = %q, want empty", got)
		}
		reader := bufio.NewReader(resp.Body)
		line1, err := reader.ReadString('\n')
		if err != nil || line1 != "event: snapshot\n" {
			t.Fatalf("SSE first line = %q err=%v", line1, err)
		}
		close(release)
		rest, err := io.ReadAll(reader)
		if err != nil || !strings.Contains(string(rest), "event: done\n") {
			t.Fatalf("SSE tail = %q err=%v", string(rest), err)
		}
	})

	t.Run("websocket_hijack_with_accept_encoding_gzip", func(t *testing.T) {
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			if err := rw.Flush(); err != nil {
				return
			}
			buf := make([]byte, 4)
			if _, err := io.ReadFull(rw, buf); err != nil {
				return
			}
			_, _ = rw.Write(buf)
			_ = rw.Flush()
		}))
		t.Cleanup(backend.Close)

		proxy, err := NewProxyHandler(backend.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		svc := registry.Service{Name: "ws-gzip", Type: registry.TypeProxy}
		front := httptest.NewServer(AccessLogMiddleware("ws-gzip", nil, RequestLimitsMiddleware(svc, nil, proxy)))
		t.Cleanup(front.Close)

		conn, err := net.DialTimeout("tcp", strings.TrimPrefix(front.URL, "http://"), testwait.Budget(t))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(testwait.Budget(t)))

		_, _ = fmt.Fprint(conn, "GET /ws HTTP/1.1\r\nHost: example.test\r\nAccept-Encoding: gzip\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		reader := bufio.NewReader(conn)
		statusLine, err := reader.ReadString('\n')
		if err != nil || !strings.Contains(statusLine, "101 Switching Protocols") {
			t.Fatalf("upgrade status = %q err=%v", statusLine, err)
		}
		for {
			h, err := reader.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if h == "\r\n" {
				break
			}
		}
		if _, err := conn.Write([]byte("PONG")); err != nil {
			t.Fatal(err)
		}
		echo := make([]byte, 4)
		if _, err := io.ReadFull(reader, echo); err != nil || string(echo) != "PONG" {
			t.Fatalf("ws echo = %q err=%v, want PONG", echo, err)
		}
	})
}

func TestProxyGzip_GatewayAndPreserveHostModes(t *testing.T) {
	payload := strings.Repeat("gateway and preserve-host gzip verification payload\n", 40)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"gw-etag"`)
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(backend.Close)

	t.Run("gateway_proxy_compresses_and_implements_closer", func(t *testing.T) {
		h, err := NewProxyHandlerWithOptions(backend.URL, nil, ProxyOptions{
			Gateway: &GatewayProxyOptions{
				Authority: func() string { return "gw.tailnet.ts.net:8443" },
				App:       "demo",
				HostLabel: "host",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		closer, ok := h.(io.Closer)
		if !ok {
			t.Fatalf("gateway handler %T does not implement io.Closer", h)
		}
		defer closer.Close()

		front := httptest.NewServer(h)
		t.Cleanup(front.Close)
		req, _ := http.NewRequest(http.MethodGet, front.URL+"/", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := rawHTTPClient().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.Header.Get("Content-Encoding") != "gzip" {
			t.Fatalf("gateway Content-Encoding = %q, want gzip", resp.Header.Get("Content-Encoding"))
		}
		if resp.Header.Get("ETag") != `W/"gw-etag"` {
			t.Fatalf("gateway ETag = %q, want weakened", resp.Header.Get("ETag"))
		}
		if string(gunzipAll(t, body)) != payload {
			t.Fatal("gateway decompressed body mismatch")
		}
	})

	t.Run("preserve_host_proxy_compresses", func(t *testing.T) {
		h, err := NewProxyHandlerWithOptions(backend.URL, nil, ProxyOptions{
			PreserveHost:  true,
			CanonicalHost: func() string { return "app.tailnet.ts.net" },
		})
		if err != nil {
			t.Fatal(err)
		}
		front := httptest.NewServer(h)
		t.Cleanup(front.Close)
		req, _ := http.NewRequest(http.MethodGet, front.URL+"/", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := rawHTTPClient().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.Header.Get("Content-Encoding") != "gzip" {
			t.Fatalf("preserve-host Content-Encoding = %q, want gzip", resp.Header.Get("Content-Encoding"))
		}
		if string(gunzipAll(t, body)) != payload {
			t.Fatal("preserve-host decompressed body mismatch")
		}
	})
}

func TestProxyGzip_StreamingFlushSemantics(t *testing.T) {
	t.Run("small_chunk_flush_commits_passthrough_without_stalling", func(t *testing.T) {
		release := make(chan struct{})
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "{\"seq\":1}\n")
			w.(http.Flusher).Flush()
			<-release
			_, _ = io.WriteString(w, "{\"seq\":2}\n")
			w.(http.Flusher).Flush()
		}))
		t.Cleanup(backend.Close)
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		proxy, err := NewProxyHandler(backend.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		front := httptest.NewServer(proxy)
		t.Cleanup(front.Close)

		req, _ := http.NewRequest(http.MethodGet, front.URL+"/stream", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		client := rawHTTPClient()
		client.Timeout = testwait.Budget(t)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		if got := resp.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("small flushed chunk got Content-Encoding = %q, want empty", got)
		}
		reader := bufio.NewReader(resp.Body)
		line1, err := reader.ReadString('\n')
		if err != nil || line1 != "{\"seq\":1}\n" {
			t.Fatalf("first streamed line = %q err=%v", line1, err)
		}
		close(release)
		line2, err := reader.ReadString('\n')
		if err != nil || line2 != "{\"seq\":2}\n" {
			t.Fatalf("second streamed line = %q err=%v", line2, err)
		}
	})

	t.Run("large_chunk_streams_gzip_before_backend_finishes", func(t *testing.T) {
		release := make(chan struct{})
		chunk1 := strings.Repeat("A", 1024) + "\n"
		chunk2 := strings.Repeat("B", 1024) + "\n"
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, chunk1)
			w.(http.Flusher).Flush()
			<-release
			_, _ = io.WriteString(w, chunk2)
			w.(http.Flusher).Flush()
		}))
		t.Cleanup(backend.Close)
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		proxy, err := NewProxyHandler(backend.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		front := httptest.NewServer(proxy)
		t.Cleanup(front.Close)

		req, _ := http.NewRequest(http.MethodGet, front.URL+"/big-stream", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		client := rawHTTPClient()
		client.Timeout = testwait.Budget(t)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("large streamed chunk Content-Encoding = %q, want gzip", got)
		}
		gzr, err := gzip.NewReader(resp.Body)
		if err != nil {
			t.Fatalf("gzip.NewReader() error = %v", err)
		}
		defer gzr.Close()
		reader := bufio.NewReader(gzr)
		got1, err := reader.ReadString('\n')
		if err != nil || got1 != chunk1 {
			t.Fatalf("first gzipped stream chunk len=%d err=%v, want len=%d", len(got1), err, len(chunk1))
		}
		close(release)
		got2, err := reader.ReadString('\n')
		if err != nil || got2 != chunk2 {
			t.Fatalf("second gzipped stream chunk len=%d err=%v, want len=%d", len(got2), err, len(chunk2))
		}
	})
}

func TestProxyGzip_MultiWriteThresholdAndSniff(t *testing.T) {
	part := "<div>" + strings.Repeat("x", 190) + "</div>" // 201 bytes each
	want := strings.Repeat(part, 3)                       // 603 bytes total

	for _, withCT := range []bool{true, false} {
		name := "with_ct"
		if !withCT {
			name = "sniff_across_writes"
		}
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h := proxyGzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if withCT {
					w.Header().Set("Content-Type", "text/html")
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(want)))
				w.WriteHeader(http.StatusOK)
				for range 3 {
					if _, err := io.WriteString(w, part); err != nil {
						t.Errorf("Write() error = %v", err)
					}
				}
			}))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			h.ServeHTTP(rec, req)

			if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
				t.Fatalf("Content-Encoding = %q, want gzip", got)
			}
			if got := rec.Header().Get("Content-Length"); got != "" {
				t.Fatalf("Content-Length = %q, want deleted", got)
			}
			if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
				t.Fatalf("Content-Type = %q, want text/html*", got)
			}
			if got := string(gunzipAll(t, rec.Body.Bytes())); got != want {
				t.Fatalf("decompressed len = %d, want %d", len(got), len(want))
			}
		})
	}
}

func TestProxyGzip_AbortPanicDoesNotForgeTrailer(t *testing.T) {
	rec := httptest.NewRecorder()
	h := proxyGzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, strings.Repeat("partial body before upstream reset ", 40))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	req := httptest.NewRequest(http.MethodGet, "/aborted", nil)
	req.Header.Set("Accept-Encoding", "gzip")

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		h.ServeHTTP(rec, req)
	}()
	if recovered != http.ErrAbortHandler {
		t.Fatalf("recovered panic = %v, want http.ErrAbortHandler", recovered)
	}
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", rec.Header().Get("Content-Encoding"))
	}
	gzr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip.NewReader() error = %v (expected partial stream with header)", err)
	}
	defer gzr.Close()
	if _, err := io.ReadAll(gzr); err == nil {
		t.Fatal("aborted gzip stream decoded cleanly without EOF error; trailer was forged")
	}
}

func TestProxyGzip_Informational1xxThenCompressed200(t *testing.T) {
	payload := strings.Repeat("<link>early hints followed by large html</link>\n", 40)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</app.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(backend.Close)

	proxy, err := NewProxyHandler(backend.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(proxy)
	t.Cleanup(front.Close)

	req, _ := http.NewRequest(http.MethodGet, front.URL+"/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := rawHTTPClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", resp.Header.Get("Content-Encoding"))
	}
	if string(gunzipAll(t, body)) != payload {
		t.Fatal("decompressed body mismatch after 103 Early Hints")
	}
}

type deadlineTrackingResponseWriter struct {
	*httptest.ResponseRecorder
	deadlineSet bool
}

func (w *deadlineTrackingResponseWriter) SetWriteDeadline(time.Time) error {
	w.deadlineSet = true
	return nil
}

func TestProxyGzip_ResponseControllerUnwrapAndConcurrency(t *testing.T) {
	t.Run("unwrap_preserves_set_write_deadline", func(t *testing.T) {
		base := &deadlineTrackingResponseWriter{ResponseRecorder: httptest.NewRecorder()}
		h := proxyGzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
				t.Errorf("SetWriteDeadline() error = %v", err)
			}
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, strings.Repeat("deadline unwrap ok\n", 40))
		}))
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		h.ServeHTTP(base, req)
		if !base.deadlineSet {
			t.Fatal("ResponseController.SetWriteDeadline did not unwrap through gzipResponseWriter")
		}
		if base.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", base.Header().Get("Content-Encoding"))
		}
	})

	t.Run("concurrent_pool_reuse", func(t *testing.T) {
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := r.URL.Query().Get("id")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, strings.Repeat(`{"worker":"`+id+`","msg":"hello"}`+"\n", 40))
		}))
		t.Cleanup(backend.Close)

		proxy, err := NewProxyHandler(backend.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		front := httptest.NewServer(proxy)
		t.Cleanup(front.Close)
		client := rawHTTPClient()

		errs := make(chan error, 16)
		for i := range 16 {
			go func(idx int) {
				id := strconv.Itoa(idx)
				want := strings.Repeat(`{"worker":"`+id+`","msg":"hello"}`+"\n", 40)
				req, err := http.NewRequest(http.MethodGet, front.URL+"/?id="+id, nil)
				if err != nil {
					errs <- err
					return
				}
				req.Header.Set("Accept-Encoding", "gzip")
				resp, err := client.Do(req)
				if err != nil {
					errs <- err
					return
				}
				raw, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					errs <- err
					return
				}
				if resp.Header.Get("Content-Encoding") != "gzip" {
					errs <- fmt.Errorf("worker %s: Content-Encoding = %q", id, resp.Header.Get("Content-Encoding"))
					return
				}
				gzr, err := gzip.NewReader(bytes.NewReader(raw))
				if err != nil {
					errs <- err
					return
				}
				plain, err := io.ReadAll(gzr)
				_ = gzr.Close()
				if err != nil {
					errs <- err
					return
				}
				if string(plain) != want {
					errs <- fmt.Errorf("worker %s: body cross-talk mismatch", id)
					return
				}
				errs <- nil
			}(i)
		}
		for range 16 {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestIsCompressibleContentTypeMatrix(t *testing.T) {
	tests := []struct {
		ct   string
		want bool
	}{
		{"text/html; charset=utf-8", true},
		{"text/plain", true},
		{"text/css", true},
		{"text/javascript", true},
		{"application/json; charset=utf-8", true},
		{"application/javascript", true},
		{"application/xml", true},
		{"image/svg+xml", true},
		{"application/problem+json", true},
		{"application/manifest+json", true},
		{"application/wasm", true},
		{"text/event-stream", false},
		{"text/event-stream; charset=utf-8", false},
		{"application/x-ndjson", false},
		{"application/jsonl", false},
		{"image/png", false},
		{"image/jpeg", false},
		{"image/webp", false},
		{"video/mp4", false},
		{"audio/mpeg", false},
		{"font/woff2", false},
		{"application/gzip", false},
		{"application/zip", false},
		{"application/pdf", false},
		{"application/octet-stream", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := isCompressibleContentType(tt.ct); got != tt.want {
			t.Errorf("isCompressibleContentType(%q) = %v, want %v", tt.ct, got, tt.want)
		}
	}
}

type unwrapOnlyResponseWriter struct {
	inner http.ResponseWriter
}

func (u *unwrapOnlyResponseWriter) Header() http.Header         { return u.inner.Header() }
func (u *unwrapOnlyResponseWriter) Write(p []byte) (int, error) { return u.inner.Write(p) }
func (u *unwrapOnlyResponseWriter) WriteHeader(code int)        { u.inner.WriteHeader(code) }
func (u *unwrapOnlyResponseWriter) Unwrap() http.ResponseWriter { return u.inner }

func TestProxyGzip_FlushUnwrapsThroughNonFlusherMiddleware(t *testing.T) {
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "hello")
		w.(http.Flusher).Flush()
		<-release
	}))
	t.Cleanup(backend.Close)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	proxy, err := NewProxyHandler(backend.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Wrap the ResponseWriter in a middleware that implements only Unwrap() (like
	// revocableWriter in block_gate.go), verifying gzipResponseWriter.Flush uses
	// http.ResponseController instead of a direct http.Flusher type assertion.
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.ServeHTTP(&unwrapOnlyResponseWriter{inner: w}, r)
	}))
	t.Cleanup(front.Close)

	req, _ := http.NewRequest(http.MethodGet, front.URL+"/sse", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	client := rawHTTPClient()
	client.Timeout = testwait.Budget(t)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	first := make([]byte, 5)
	if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != "hello" {
		t.Fatalf("SSE through Unwrap-only middleware = %q err=%v, want hello", first, err)
	}
	close(release)
}

func TestProxyGzip_BufferingAbortPreservesUpstreamStatus(t *testing.T) {
	rec := httptest.NewRecorder()
	outer := &responseWriter{ResponseWriter: rec, status: http.StatusOK}
	h := proxyGzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"partial"}`)
		panic(http.ErrAbortHandler)
	}))
	req := httptest.NewRequest(http.MethodGet, "/fail", nil)
	req.Header.Set("Accept-Encoding", "gzip")

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		h.ServeHTTP(outer, req)
	}()
	if recovered != http.ErrAbortHandler {
		t.Fatalf("recovered panic = %v, want http.ErrAbortHandler", recovered)
	}
	if outer.status != http.StatusInternalServerError {
		t.Fatalf("outer recorded status = %d, want 500", outer.status)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("aborted buffering wrote %d body bytes, want 0", rec.Body.Len())
	}
}

func TestProxyGzip_PredeclaredTrailerPassthrough(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Trailer", "X-Checksum")
		w.WriteHeader(http.StatusOK)
		w.Header().Set("X-Checksum", "sha256-empty")
	}))
	t.Cleanup(backend.Close)

	proxy, err := NewProxyHandler(backend.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(proxy)
	t.Cleanup(front.Close)

	req, _ := http.NewRequest(http.MethodGet, front.URL+"/trailer", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := rawHTTPClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(body) != 0 {
		t.Fatalf("body len = %d, want 0", len(body))
	}
	if got := resp.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want empty", got)
	}
	if got := resp.Header.Get("X-Checksum"); got != "" {
		t.Fatalf("X-Checksum leaked into initial headers: %q", got)
	}
	if got := resp.Trailer.Get("X-Checksum"); got != "sha256-empty" {
		t.Fatalf("Trailer X-Checksum = %q, want sha256-empty", got)
	}
}
