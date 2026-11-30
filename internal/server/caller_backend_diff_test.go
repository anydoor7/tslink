package server

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
)

// Paths that try to leave the allowed /api/ prefix once a backend decodes,
// cleans, case-folds or trims them. TSLink must refuse each one, or forward
// it in a form the backend still resolves inside /api/.
var escapePaths = []string{
	"/api/../admin/x",
	"/api/%2e%2e/admin/x",
	"/api/%2E%2E/admin/x",
	"/api/.%2e/admin/x",
	"/api/%2e./admin/x",
	"/api%2f..%2fadmin/x",
	"/api/..%2fadmin/x",
	"/api/..%2Fadmin/x",
	"/api/%252e%252e/admin/x",
	"/api/%252f..%252fadmin/x",
	"/api/..;/admin/x",
	"/api/..%3b/admin/x",
	`/api/..\admin/x`,
	"/api/..%5cadmin/x",
	"/api/%5c..%5cadmin/x",
	"/api//../admin/x",
	"/api/./../admin/x",
	"/api/..%20/admin/x",
	"/api/.. /admin/x",
	"/api/...%20/admin/x",
	"/api/..%09/admin/x",
	"/api/..%00/admin/x",
	"/api/%c0%ae%c0%ae/admin/x",
	"/api/%e0%80%ae%e0%80%ae/admin/x",
	"/API/../admin/x",
	"/api/x/../../admin/x",
	"//admin/x",
	"/api/%2e%2e%2fadmin/x",
	"/api/x?/../../admin/x",
	"/api/x#/../../admin/x",
}

const (
	inside  = "INSIDE-API"
	outside = "OUTSIDE-ADMIN"
)

// decodingForwarder is the "decode, then pass on" chain: it percent-decodes
// the path, trims trailing dots and spaces from each name as Windows does,
// cleans it, and routes the result.
func decodingForwarder() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decoded, err := url.PathUnescape(r.URL.EscapedPath())
		if err != nil {
			http.Error(w, "bad", 400)
			return
		}
		decoded = strings.ReplaceAll(decoded, `\`, "/")
		parts := strings.Split(decoded, "/")
		for i, p := range parts {
			// Windows: trailing spaces go; a name left of only dots is the
			// parent; other trailing dots go too.
			p = strings.TrimRight(p, " \t")
			if len(p) >= 2 && strings.Trim(p, ".") == "" {
				parts[i] = ".."
				continue
			}
			parts[i] = strings.TrimRight(p, ".")
		}
		clean := strings.ToLower(path.Clean("/" + strings.Join(parts, "/")))
		if strings.HasPrefix(clean, "/admin") {
			io.WriteString(w, outside)
			return
		}
		io.WriteString(w, inside)
	})
}

func goMuxBackend() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, inside) })
	mux.HandleFunc("/admin/", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, outside) })
	return mux
}

const expressBackend = `
const express = require('express');
const app = express();
app.use('/api', (req, res) => res.send('INSIDE-API'));
app.use('/admin', (req, res) => res.send('OUTSIDE-ADMIN'));
app.use((req, res) => res.status(404).send('none'));
const srv = app.listen(0, '127.0.0.1', () => console.log('PORT ' + srv.address().port));
`

const starletteBackend = `
import socket, sys, uvicorn
from starlette.applications import Starlette
from starlette.responses import PlainTextResponse
from starlette.routing import Route
async def api(request): return PlainTextResponse("INSIDE-API")
async def admin(request): return PlainTextResponse("OUTSIDE-ADMIN")
app = Starlette(routes=[Route("/api/{rest:path}", api), Route("/admin/{rest:path}", admin)])
s = socket.socket(); s.bind(("127.0.0.1", 0)); port = s.getsockname()[1]; s.close()
print("PORT", port, flush=True)
uvicorn.run(app, host="127.0.0.1", port=port, log_level="error")
`

// startScriptBackend runs a backend script and returns its base URL.
func startScriptBackend(t *testing.T, interpreter, probeFlag, probeCode, source, ext string) string {
	t.Helper()
	bin, err := exec.LookPath(interpreter)
	if err != nil {
		t.Skipf("%s not installed", interpreter)
	}
	// The test HOME is a temp dir; a backend framework installed in the
	// user's site-packages or node path is found through the real home. The
	// child is a disposable backend and touches no TSLink state.
	env := os.Environ()
	if u, err := user.Current(); err == nil {
		env = append(env, "HOME="+u.HomeDir)
	}
	probeCmd := exec.Command(bin, probeFlag, probeCode)
	probeCmd.Env = env
	if out, err := probeCmd.CombinedOutput(); err != nil {
		t.Skipf("%s backend framework unavailable: %s", interpreter, strings.TrimSpace(string(out)))
	}
	script := filepath.Join(t.TempDir(), "backend"+ext)
	if err := os.WriteFile(script, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, script)
	cmd.Env = env
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = cmd.Wait() })
	line := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "PORT ") {
				line <- strings.TrimPrefix(sc.Text(), "PORT ")
				return
			}
		}
	}()
	select {
	case port := <-line:
		base := "http://127.0.0.1:" + strings.TrimSpace(port)
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if c, err := net.Dial("tcp", strings.TrimPrefix(base, "http://")); err == nil {
				c.Close()
				return base
			}
		}
		t.Fatalf("%s backend never accepted", interpreter)
	case <-time.After(20 * time.Second):
		t.Fatalf("%s backend did not start", interpreter)
	}
	return ""
}

// rawGet sends target byte for byte on the wire, as an attacker would.
func rawGet(t *testing.T, base, target string) (int, string) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: docs.test\r\nConnection: close\r\n\r\n", target)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// TestCallerPathDifferentialBackends drives every escape path through the real
// gate and proxy to real backends. Positive and negative controls prove each
// backend would answer "outside" when asked directly, so a pass is not an
// artifact of a backend that cannot route.
func TestCallerPathDifferentialBackends(t *testing.T) {
	backends := []struct {
		name  string
		start func(t *testing.T) string
	}{
		{"go-servemux", func(t *testing.T) string { s := httptest.NewServer(goMuxBackend()); t.Cleanup(s.Close); return s.URL }},
		{"decoding-forwarder", func(t *testing.T) string {
			s := httptest.NewServer(decodingForwarder())
			t.Cleanup(s.Close)
			return s.URL
		}},
		{"node-express", func(t *testing.T) string {
			return startScriptBackend(t, "node", "-e", "require('express')", expressBackend, ".js")
		}},
		{"python-starlette", func(t *testing.T) string {
			return startScriptBackend(t, "python3", "-c", "import starlette, uvicorn", starletteBackend, ".py")
		}},
	}
	for _, b := range backends {
		t.Run(b.name, func(t *testing.T) {
			target := b.start(t)
			if code, body := rawGet(t, target, "/admin/x"); code != 200 || body != outside {
				t.Fatalf("negative control: backend answered /admin/x with %d %q", code, body)
			}
			f := newCallerFixture(t, nil, nil)
			f.rebuildProxy(target)
			f.setRules(callerpolicy.Rule{Principal: "tag:agent", Methods: []string{"GET"}, PathPrefixes: []string{"/api/"}})
			f.who.set("tagged-devices", "nA", "agent", "tag:agent")
			base := serveFixture(t, f)
			if code, body := rawGet(t, base, "/api/ok"); code != 200 || body != inside {
				t.Fatalf("positive control through TSLink: %d %q", code, body)
			}
			if code, _ := rawGet(t, base, "/admin/x"); code != 403 {
				t.Fatalf("direct /admin/x through TSLink: %d", code)
			}
			refused := 0
			for _, p := range escapePaths {
				code, body := rawGet(t, base, p)
				if os.Getenv("W2315_DEBUG") != "" {
					t.Logf("%s %q -> %d %q", b.name, p, code, body)
				}
				if strings.Contains(body, outside) {
					t.Errorf("%s: %q reached the backend outside /api/ (%d)", b.name, p, code)
				}
				if code == 400 || code == 403 {
					refused++
				}
			}
			t.Logf("%s: %d of %d escape paths refused by TSLink, none resolved outside /api/", b.name, refused, len(escapePaths))
		})
	}
}

// TSLink's own file server, the Windows trailing-dot/space case included:
// nothing under /admin/ is served to a caller confined to /api/.
func TestCallerPathDifferentialFileServer(t *testing.T) {
	root := t.TempDir()
	for name, body := range map[string]string{"api/ok.txt": inside, "admin/x": outside, "admin/secret.txt": outside} {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files, err := NewFileHandler(root)
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	f := newCallerFixture(t, nil, files)
	f.setRules(callerpolicy.Rule{Principal: "tag:agent", Methods: []string{"GET"}, PathPrefixes: []string{"/api/"}})
	f.who.set("tagged-devices", "nA", "agent", "tag:agent")
	base := serveFixture(t, f)
	if code, body := rawGet(t, base, "/api/ok.txt"); code != 200 || body != inside {
		t.Fatalf("positive control: %d %q", code, body)
	}
	for _, p := range escapePaths {
		if code, body := rawGet(t, base, p); strings.Contains(body, outside) {
			t.Errorf("file server served %q outside /api/ (%d)", p, code)
		}
	}
}
