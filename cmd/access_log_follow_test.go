package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/config"
	"github.com/anydoor7/tslink/internal/mcpscope"
	"github.com/anydoor7/tslink/internal/output"
	"github.com/anydoor7/tslink/internal/testenv"
)

// installMixedAccessLog installs the shared v0.4/v0.5 fixture verbatim.
func installMixedAccessLog(t *testing.T) string {
	t.Helper()
	testenv.SetHome(t, t.TempDir())
	dir, err := config.Dir()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../internal/accesslog/testdata/mixed-v04-v05.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(dir, "access-log"), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "access-log", "2030-01-02-000000.jsonl"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

type lineWriter struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	lines chan struct{}
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	for range bytes.Count(p, []byte("\n")) {
		w.lines <- struct{}{}
	}
	return len(p), nil
}

func (w *lineWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func followLines(t *testing.T, dir string, a accessLogArguments, asJSON bool, n int) []string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w := &lineWriter{lines: make(chan struct{}, 64)}
	done := make(chan error, 1)
	go func() { done <- followAccessLogAt(ctx, dir, a, asJSON, w) }()
	for i := 0; i < n; i++ {
		select {
		case <-w.lines:
		case err := <-done:
			t.Fatalf("follow ended early: %v (%s)", err, w.String())
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out after %d lines: %s", i, w.String())
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("interrupt must end the tail cleanly: %v", err)
	}
	return strings.Split(strings.TrimSpace(w.String()), "\n")
}

func TestAccessLogFollowJSONAndText(t *testing.T) {
	dir := installMixedAccessLog(t)
	lines := followLines(t, dir, accessLogArguments{AfterEventID: "01Q3G91PW00000000000000003", App: "photos"}, true, 3)
	want := []string{"gap:rotated", "01Q3G91QV80000000000000007", "01Q3G91RTG0000000000000006"}
	if len(lines) != len(want) {
		t.Fatal(lines)
	}
	for i, line := range lines {
		var envelope struct {
			OK      bool   `json:"ok"`
			Command string `json:"command"`
			Data    struct {
				Gap   string `json:"gap"`
				Event *struct {
					EventID string `json:"event_id"`
					App     string `json:"app"`
				} `json:"event"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(line), &envelope); err != nil || !envelope.OK || envelope.Command != "access log" {
			t.Fatalf("line %d %q: %v", i, line, err)
		}
		got := "gap:" + envelope.Data.Gap
		if envelope.Data.Event != nil {
			got = envelope.Data.Event.EventID
		}
		if got != want[i] {
			t.Fatalf("line %d: %s", i, line)
		}
	}
	text := followLines(t, dir, accessLogArguments{AfterEventID: "01Q3G91RTG0000000000000005"}, false, 1)
	if len(text) != 1 || !strings.Contains(text[0], " photos agent-2 tcp_open ") {
		t.Fatal(text)
	}
}

func TestAccessLogFollowUsage(t *testing.T) {
	dir := installMixedAccessLog(t)
	err := followAccessLogAt(context.Background(), dir, accessLogArguments{AfterEventID: "nope"}, false, &bytes.Buffer{})
	if output.ExitCode(err) != output.ExitUsage {
		t.Fatalf("invalid cursor: %v", err)
	}
	logCmd, _, err := rootCmd.Find([]string{"access", "log"})
	if err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"limit", "since", "until"} {
		value := map[string]string{"limit": "5", "since": "1h", "until": "2030-01-02T00:00:00Z"}[flag]
		logCmd.Flags().Set("follow", "true")
		logCmd.Flags().Set(flag, value)
		err := logCmd.RunE(logCmd, nil)
		logCmd.Flags().Set("follow", "false")
		logCmd.Flags().Lookup(flag).Changed = false
		logCmd.Flags().Set(flag, map[string]string{"limit": "100"}[flag])
		logCmd.Flags().Lookup(flag).Changed = false
		if output.ExitCode(err) != output.ExitUsage || !strings.Contains(err.Error(), "--"+flag) {
			t.Fatalf("--follow --%s: %v", flag, err)
		}
	}
	logCmd.Flags().Lookup("follow").Changed = false
}

// MCP access_log: the scope's authority filter runs before cursor paging, the
// cursor fields validate against the published output schema, and gaps are
// reported, never skipped.
func TestMCPAccessLogCursorScopedPaging(t *testing.T) {
	dir := installMixedAccessLog(t)
	paths := mcpSharePaths(t)
	paths.Registry = filepath.Join(dir, "registry.json")
	var out bytes.Buffer
	actions := defaultMCPActions(paths, &out)
	session := mcpscope.Session{Who: "viewer", Scope: mcpscope.Scope{Role: "viewer", Apps: []string{"photos"}, Inventory: true}}
	actions.session = &session
	call := func(args string) map[string]any {
		t.Helper()
		result, err := callMCPTool(context.Background(), actions, "access_log", json.RawMessage(args))
		if err != nil || result.IsError {
			t.Fatal(args, result, err)
		}
		b, _ := json.Marshal(result.StructuredContent)
		var payload map[string]any
		if err = json.Unmarshal(b, &payload); err != nil {
			t.Fatal(err)
		}
		if err = validateMCPJSONSchema(accessLogOutputSchema("access_log"), payload, "$"); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), `"docs"`) || strings.Contains(string(b), "carol") || strings.Contains(string(b), "blk-1") {
			t.Fatalf("scope leaked: %s", b)
		}
		return payload
	}
	ids := func(p map[string]any) []string {
		out := []string{}
		for _, e := range p["events"].([]any) {
			out = append(out, e.(map[string]any)["event_id"].(string))
		}
		return out
	}
	page := call(`{"after_event_id":"01Q3G91PW00000000000000001","limit":1}`)
	if got := ids(page); len(got) != 1 || got[0] != "01Q3G91QV80000000000000007" || page["truncated"] != true || page["next_after_event_id"] != "01Q3G91QV80000000000000007" || page["gap"] != nil {
		t.Fatalf("page 1: %v", page)
	}
	page = call(`{"after_event_id":"` + page["next_after_event_id"].(string) + `","limit":1}`)
	if got := ids(page); len(got) != 1 || got[0] != "01Q3G91RTG0000000000000006" || page["truncated"] != false {
		t.Fatalf("page 2: %v", page)
	}
	page = call(`{"after_event_id":"01Q3G91PW00000000000000003"}`)
	if page["gap"] != true || len(page["gap_reasons"].([]any)) != 1 || page["gap_reasons"].([]any)[0] != "rotated" {
		t.Fatalf("gap: %v", page)
	}
	// Owner control: the unscoped page includes the other app.
	actions.session = &mcpscope.Session{Who: "owner", Scope: mcpscope.Scope{Role: "owner"}}
	result, err := callMCPTool(context.Background(), actions, "access_log", json.RawMessage(`{"after_event_id":"01Q3G91PW00000000000000001","limit":1}`))
	b, _ := json.Marshal(result.StructuredContent)
	if err != nil || !strings.Contains(string(b), "01Q3G91PW00000000000000002") {
		t.Fatalf("owner page: %s %v", b, err)
	}
	result, err = callMCPTool(context.Background(), actions, "access_log", json.RawMessage(`{"after_event_id":"x"}`))
	if err == nil && (result == nil || !result.IsError) {
		t.Fatal("invalid cursor accepted")
	}
}
