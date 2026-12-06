package server

import (
	"bufio"
	"compress/gzip"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const proxyGzipMinBytes = 512

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, err := gzip.NewWriterLevel(io.Discard, gzip.DefaultCompression)
		if err != nil {
			panic(err)
		}
		return w
	},
}

// proxyGzipMiddleware transparently compresses eligible HTTP proxy responses
// on demand with gzip. Requests that do not negotiate gzip, or that use HEAD,
// CONNECT, Range, or protocol Upgrade, pass straight through with zero wrapper
// allocation.
func proxyGzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !shouldAttemptGzip(r) {
			next.ServeHTTP(w, r)
			return
		}
		grw := &gzipResponseWriter{w: w}
		completed := false
		defer func() {
			grw.release(completed)
		}()
		next.ServeHTTP(grw, r)
		completed = true
	})
}

func shouldAttemptGzip(r *http.Request) bool {
	if r.Method == http.MethodHead || r.Method == http.MethodConnect {
		return false
	}
	if r.Header.Get("Range") != "" {
		return false
	}
	if isUpgradeRequest(r.Header) {
		return false
	}
	return acceptsGzip(r.Header)
}

func isUpgradeRequest(h http.Header) bool {
	if strings.TrimSpace(h.Get("Upgrade")) != "" {
		return true
	}
	return headerHasToken(h, "Connection", "upgrade")
}

// acceptsGzip evaluates RFC 9110 §12.5.3 Accept-Encoding negotiation for gzip
// (including x-gzip). An explicit gzip/x-gzip entry overrides wildcard "*";
// any explicit q=0 or malformed parameter on gzip/x-gzip/"*" fails closed.
func acceptsGzip(h http.Header) bool {
	values := h.Values("Accept-Encoding")
	if len(values) == 0 {
		return false
	}
	var (
		explicitSeen    bool
		explicitAllowed bool
		explicitDenied  bool
		wildcardSeen    bool
		wildcardAllowed bool
		wildcardDenied  bool
	)
	for _, raw := range values {
		for item := range strings.SplitSeq(raw, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			coding, params, hasParams := strings.Cut(item, ";")
			coding = strings.ToLower(strings.TrimSpace(coding))
			if coding != "gzip" && coding != "x-gzip" && coding != "*" {
				continue
			}
			q := 1.0
			valid := true
			if hasParams {
				q, valid = parseAcceptEncodingQ(params)
			}
			if coding == "*" {
				wildcardSeen = true
				if !valid || q == 0 {
					wildcardDenied = true
				} else {
					wildcardAllowed = true
				}
			} else {
				explicitSeen = true
				if !valid || q == 0 {
					explicitDenied = true
				} else {
					explicitAllowed = true
				}
			}
		}
	}
	if explicitSeen {
		return explicitAllowed && !explicitDenied
	}
	if wildcardSeen {
		return wildcardAllowed && !wildcardDenied
	}
	return false
}

// parseAcceptEncodingQ parses RFC 9110 §12.5.3 weight parameters (;q=<qvalue>).
// Missing "=", non-q parameters, duplicate q parameters, or invalid qvalues
// fail closed.
func parseAcceptEncodingQ(params string) (float64, bool) {
	seenQ := false
	q := 1.0
	for part := range strings.SplitSeq(params, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return 0, false
		}
		if !strings.EqualFold(strings.TrimSpace(k), "q") {
			return 0, false
		}
		if seenQ {
			return 0, false
		}
		parsed, valid := parseQValue(strings.TrimSpace(v))
		if !valid {
			return 0, false
		}
		q = parsed
		seenQ = true
	}
	if !seenQ {
		return 0, false
	}
	return q, true
}

// parseQValue validates RFC 9110 §12.4.2 qvalue grammar:
//
//	qvalue = ( "0" [ "." 0*3DIGIT ] ) / ( "1" [ "." 0*3("0") ] )
func parseQValue(s string) (float64, bool) {
	if len(s) == 0 || len(s) > 5 {
		return 0, false
	}
	switch s[0] {
	case '0':
		if len(s) == 1 {
			return 0, true
		}
		if s[1] != '.' {
			return 0, false
		}
		if len(s) == 2 {
			return 0, true
		}
		val := 0.0
		scale := 0.1
		for i := 2; i < len(s); i++ {
			c := s[i]
			if c < '0' || c > '9' {
				return 0, false
			}
			val += float64(c-'0') * scale
			scale *= 0.1
		}
		return val, true
	case '1':
		if len(s) == 1 {
			return 1, true
		}
		if s[1] != '.' {
			return 0, false
		}
		for i := 2; i < len(s); i++ {
			if s[i] != '0' {
				return 0, false
			}
		}
		return 1, true
	default:
		return 0, false
	}
}

func isCompressibleContentType(raw string) bool {
	mt, _, _ := strings.Cut(raw, ";")
	mt = strings.ToLower(strings.TrimSpace(mt))
	if mt == "" || mt == "text/event-stream" {
		return false
	}
	if strings.HasPrefix(mt, "text/") {
		return true
	}
	if strings.HasSuffix(mt, "+json") || strings.HasSuffix(mt, "+xml") {
		return true
	}
	switch mt {
	case "application/json",
		"application/javascript",
		"application/x-javascript",
		"application/ecmascript",
		"application/xml",
		"application/graphql",
		"application/x-www-form-urlencoded",
		"application/wasm",
		"font/ttf",
		"font/otf",
		"application/vnd.ms-fontobject":
		return true
	}
	return false
}

func headerHasToken(h http.Header, key, want string) bool {
	for _, raw := range h.Values(key) {
		for tok := range strings.SplitSeq(raw, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), want) {
				return true
			}
		}
	}
	return false
}

func headerHasDirective(h http.Header, key, want string) bool {
	for _, raw := range h.Values(key) {
		for part := range strings.SplitSeq(raw, ",") {
			dir, _, _ := strings.Cut(part, "=")
			if strings.EqualFold(strings.TrimSpace(dir), want) {
				return true
			}
		}
	}
	return false
}

func ensureVaryAcceptEncoding(h http.Header) {
	vals := h.Values("Vary")
	for _, raw := range vals {
		for tok := range strings.SplitSeq(raw, ",") {
			tok = strings.TrimSpace(tok)
			if strings.EqualFold(tok, "Accept-Encoding") || tok == "*" {
				return
			}
		}
	}
	if len(vals) == 1 && strings.TrimSpace(vals[0]) != "" {
		h.Set("Vary", strings.TrimSpace(vals[0])+", Accept-Encoding")
		return
	}
	h.Add("Vary", "Accept-Encoding")
}

func weakenStrongETag(h http.Header) {
	etag := strings.TrimSpace(h.Get("ETag"))
	if strings.HasPrefix(etag, `"`) {
		h.Set("ETag", "W/"+etag)
	}
}

func canCompressResponseHeaders(status int, h http.Header) (eligible, knownLarge, needSniff bool) {
	if status < 200 || status == http.StatusNoContent || status == http.StatusNotModified || status == http.StatusPartialContent {
		return false, false, false
	}
	if strings.TrimSpace(h.Get("Content-Encoding")) != "" {
		return false, false, false
	}
	if strings.TrimSpace(h.Get("Content-Range")) != "" {
		return false, false, false
	}
	if strings.TrimSpace(h.Get("Trailer")) != "" || len(h["Trailer"]) > 0 {
		return false, false, false
	}
	if headerHasDirective(h, "Cache-Control", "no-transform") {
		return false, false, false
	}
	if clStr := strings.TrimSpace(h.Get("Content-Length")); clStr != "" {
		if cl, err := strconv.ParseInt(clStr, 10, 64); err == nil && cl >= 0 {
			if cl < proxyGzipMinBytes {
				return false, false, false
			}
			knownLarge = true
		}
	}
	if ctVals, present := h["Content-Type"]; present && ctVals == nil {
		// Explicit nil map entry disables Go's Content-Type sniffing.
		return false, false, false
	}
	if ct := h.Get("Content-Type"); ct != "" {
		if !isCompressibleContentType(ct) {
			return false, false, false
		}
		return true, knownLarge, false
	}
	return true, knownLarge, true
}

type gzipState uint8

const (
	gzipStatePending gzipState = iota
	gzipStateBuffering
	gzipStateCompressing
	gzipStatePassthrough
)

type gzipResponseWriter struct {
	w          http.ResponseWriter
	state      gzipState
	status     int
	knownLarge bool
	needSniff  bool
	buf        []byte
	gz         *gzip.Writer
}

func (grw *gzipResponseWriter) Header() http.Header {
	return grw.w.Header()
}

func (grw *gzipResponseWriter) WriteHeader(code int) {
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		if grw.state == gzipStatePending {
			grw.w.WriteHeader(code)
		}
		return
	}
	if grw.state != gzipStatePending {
		return
	}
	if code == http.StatusSwitchingProtocols {
		grw.state = gzipStatePassthrough
		grw.w.WriteHeader(code)
		return
	}
	eligible, knownLarge, needSniff := canCompressResponseHeaders(code, grw.w.Header())
	if !eligible {
		grw.state = gzipStatePassthrough
		grw.w.WriteHeader(code)
		return
	}
	grw.status = code
	grw.knownLarge = knownLarge
	grw.needSniff = needSniff
	grw.state = gzipStateBuffering
}

func (grw *gzipResponseWriter) Write(p []byte) (int, error) {
	if grw.state == gzipStatePending {
		grw.WriteHeader(http.StatusOK)
	}
	switch grw.state {
	case gzipStatePassthrough:
		return grw.w.Write(p)
	case gzipStateCompressing:
		return grw.gz.Write(p)
	}
	// gzipStateBuffering
	if len(p) == 0 {
		return 0, nil
	}
	if !grw.needSniff && grw.knownLarge {
		grw.startCompression("")
		return grw.gz.Write(p)
	}
	if len(grw.buf)+len(p) >= proxyGzipMinBytes {
		detected := ""
		if grw.needSniff {
			var sampleBuf [proxyGzipMinBytes]byte
			var sample []byte
			if len(grw.buf) == 0 {
				n := len(p)
				if n > proxyGzipMinBytes {
					n = proxyGzipMinBytes
				}
				sample = p[:n]
			} else {
				n := copy(sampleBuf[:], grw.buf)
				n += copy(sampleBuf[n:], p)
				sample = sampleBuf[:n]
			}
			detected = http.DetectContentType(sample)
			if !isCompressibleContentType(detected) {
				if err := grw.flushBufferingToPassthrough(); err != nil {
					return 0, err
				}
				return grw.w.Write(p)
			}
		}
		grw.startCompression(detected)
		if len(grw.buf) > 0 {
			buffered := grw.buf
			grw.buf = nil
			if _, err := grw.gz.Write(buffered); err != nil {
				return 0, err
			}
		}
		return grw.gz.Write(p)
	}
	grw.buf = append(grw.buf, p...)
	return len(p), nil
}

func (grw *gzipResponseWriter) startCompression(detectedContentType string) {
	h := grw.w.Header()
	if detectedContentType != "" && h.Get("Content-Type") == "" {
		h.Set("Content-Type", detectedContentType)
	}
	h.Set("Content-Encoding", "gzip")
	ensureVaryAcceptEncoding(h)
	h.Del("Content-Length")
	h.Del("Accept-Ranges")
	weakenStrongETag(h)

	grw.gz = gzipWriterPool.Get().(*gzip.Writer)
	grw.gz.Reset(grw.w)
	grw.state = gzipStateCompressing
	grw.w.WriteHeader(grw.status)
}

func (grw *gzipResponseWriter) flushBufferingToPassthrough() error {
	grw.state = gzipStatePassthrough
	grw.w.WriteHeader(grw.status)
	if len(grw.buf) > 0 {
		buffered := grw.buf
		grw.buf = nil
		_, err := grw.w.Write(buffered)
		return err
	}
	return nil
}

// Flush implements http.Flusher. Flushing after buffered body bytes arrive but
// before the 512B threshold commits to passthrough immediately so low-latency
// chunked streams never stall. An empty flush before any body bytes arrive
// (such as ReverseProxy's immediate header flush for chunked responses) waits
// for the first chunk; SSE already bypassed buffering in WriteHeader.
func (grw *gzipResponseWriter) Flush() {
	switch grw.state {
	case gzipStatePending:
		grw.state = gzipStatePassthrough
	case gzipStateBuffering:
		if len(grw.buf) == 0 {
			return
		}
		_ = grw.flushBufferingToPassthrough()
	case gzipStateCompressing:
		_ = grw.gz.Flush()
	}
	_ = http.NewResponseController(grw.w).Flush()
}

// Hijack implements http.Hijacker for protocol upgrades.
func (grw *gzipResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if grw.state == gzipStateCompressing {
		return nil, nil, errors.New("cannot hijack compressed response")
	}
	grw.state = gzipStatePassthrough
	grw.buf = nil
	return http.NewResponseController(grw.w).Hijack()
}

// Unwrap exposes the underlying ResponseWriter to http.ResponseController.
func (grw *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return grw.w
}

// release finishes buffered or compressed output on normal handler completion.
// When the handler panicked (e.g. ReverseProxy's http.ErrAbortHandler):
//   - If still buffering, forward the pending status code (without body bytes)
//     so outer access logging/event middleware records the real upstream status
//     (e.g. 5xx) rather than an implicit 200.
//   - If compressing, return the pooled writer without emitting a gzip trailer
//     so truncated responses are never forged into valid gzip streams.
func (grw *gzipResponseWriter) release(completed bool) {
	if completed {
		switch grw.state {
		case gzipStateBuffering:
			_ = grw.flushBufferingToPassthrough()
		case gzipStateCompressing:
			if grw.gz != nil {
				_ = grw.gz.Close()
			}
		}
	} else if grw.state == gzipStateBuffering {
		grw.state = gzipStatePassthrough
		grw.w.WriteHeader(grw.status)
	}
	if grw.gz != nil {
		grw.gz.Reset(io.Discard)
		gzipWriterPool.Put(grw.gz)
		grw.gz = nil
	}
	grw.buf = nil
}
