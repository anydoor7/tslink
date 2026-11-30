package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/mcpaudit"
	"github.com/anydoor7/tslink/internal/mcpscope"
	"github.com/anydoor7/tslink/internal/output"
	"github.com/anydoor7/tslink/internal/registry"
	tsRuntime "github.com/anydoor7/tslink/internal/runtime"
	"github.com/spf13/pflag"
)

// callersFixture registers apps in a temp config dir and installs a gate that
// sees a proven-stopped daemon unless the test overrides it.
func callersFixture(t *testing.T, services ...registry.Service) string {
	t.Helper()
	paths := gatewayCommandPaths(t)
	for _, svc := range services {
		if _, err := registry.Add(paths.Registry, svc); err != nil {
			t.Fatal(err)
		}
	}
	installGateFakes(t, &gateFakes{stopped: true})
	return paths.Registry
}

func resetCallersFlags(t *testing.T) {
	t.Helper()
	for _, args := range [][]string{{"callers", "list"}, {"callers", "set"}, {"callers", "add"}, {"callers", "clear"}, {"callers", "mode"}, {"callers", "forget-node"}, {"access", "explain"}} {
		c, _, err := rootCmd.Find(args)
		if err != nil || c.Name() != args[len(args)-1] {
			t.Fatalf("command %v not registered: %v", args, err)
		}
		c.Flags().VisitAll(func(f *pflag.Flag) {
			if s, ok := f.Value.(pflag.SliceValue); ok {
				_ = s.Replace(nil)
			} else if err := f.Value.Set(f.DefValue); err != nil {
				t.Fatal(err)
			}
			f.Changed = false
		})
	}
	resetRootJSONFlag(t)
}

// runCallersRoot runs one tslink command line and decodes its --json data.
func runCallersRoot(t *testing.T, args ...string) (map[string]any, error) {
	t.Helper()
	resetCallersFlags(t)
	t.Cleanup(func() { resetCallersFlags(t) })
	rootCmd.SetArgs(append(args, "--json"))
	var err error
	out := captureStdout(t, func() { err = rootCmd.Execute() })
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Data map[string]any `json:"data"`
	}
	if jerr := json.Unmarshal([]byte(out), &envelope); jerr != nil {
		t.Fatalf("%v: %v\n%s", args, jerr, out)
	}
	return envelope.Data, nil
}

func wantCode(t *testing.T, err error, code string, exit int) {
	t.Helper()
	if got, _ := registry.ErrorCode(err); got != code {
		if failure := output.NewFailureForError("", err); failure.Error == nil || failure.Error.Code != code {
			t.Fatalf("error = %v, want code %s", err, code)
		}
	}
	if failure := output.NewFailureForError("", err); failure.Code != exit {
		t.Fatalf("%s exit = %d, want %d", code, failure.Code, exit)
	}
}

func ruleList(t *testing.T, data map[string]any) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, r := range data["rules"].([]any) {
		out = append(out, r.(map[string]any))
	}
	return out
}

func strList(v any) []string {
	out := []string{}
	for _, s := range v.([]any) {
		out = append(out, s.(string))
	}
	return out
}

func TestCallersCLIRoundTrip(t *testing.T) {
	regPath := callersFixture(t,
		registry.Service{Name: "web", Type: registry.TypeProxy, Target: "http://localhost:3000", AllowedUsers: []string{"alice@example.com"}},
		registry.Service{Name: "db", Type: registry.TypeTCP, Target: "localhost:5432"},
	)
	data, err := runCallersRoot(t, "callers", "add", "web", "--principal", "tag:ci", "--method", "GET", "--method", "HEAD", "--path", "/api/", "--rate", "20/s")
	if err != nil {
		t.Fatal(err)
	}
	if data["changed"] != true || data["caller_mode"] != "rules" || data["daemon_running"] != false || !strings.Contains(data["message"].(string), "when the daemon starts") {
		t.Fatalf("add: %v", data)
	}
	rules := ruleList(t, data)
	if len(rules) != 1 || rules[0]["ordinal"] != "1" || rules[0]["state"] != "active" || rules[0]["principal"] != "tag:ci" || !slices.Equal(strList(rules[0]["methods"]), []string{"GET", "HEAD"}) {
		t.Fatalf("add rules: %v", rules)
	}
	data, err = runCallersRoot(t, "callers", "add", "web", "--principal", "node:nABC123", "--all-methods", "--upgrade", "--for", "4h")
	if err != nil {
		t.Fatal(err)
	}
	rules = ruleList(t, data)
	if len(rules) != 2 || rules[1]["ordinal"] != "2" || rules[1]["deadline"] == nil || rules[1]["all_methods_ack"] != true || !slices.Equal(strList(data["machine_nodes"]), []string{"node:nABC123"}) {
		t.Fatalf("add node rule: %v", data)
	}
	if _, err := runCallersRoot(t, "callers", "add", "web", "--principal", "tag:ci", "--all-methods", "--method", "GET"); err == nil {
		t.Fatal("--all-methods with --method accepted")
	}
	_, err = runCallersRoot(t, "callers", "add", "web", "--principal", "tag:ci", "--method", "CONNECT")
	wantCode(t, err, registry.CodeInvalidCallerRule, output.ExitUsage)
	_, err = runCallersRoot(t, "callers", "add", "db", "--principal", "tag:ci", "--method", "GET")
	wantCode(t, err, registry.CodeInvalidCallerRule, output.ExitUsage)

	data, err = runCallersRoot(t, "callers", "list")
	if err != nil {
		t.Fatal(err)
	}
	services := data["services"].([]any)
	if len(services) != 1 || services[0].(map[string]any)["app"] != "web" {
		t.Fatalf("list should show only HTTP apps: %v", data)
	}

	file := filepath.Join(t.TempDir(), "rules.json")
	if err := os.WriteFile(file, []byte(`[{"principal":"tag:deploy","methods":["POST"],"path_prefixes":["/hooks"]},{"principal":"tag:old","methods":["GET"],"expires_at":"2001-01-01T00:00:00Z"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err = runCallersRoot(t, "callers", "set", "web", "--rules-file", file)
	if err != nil {
		t.Fatal(err)
	}
	rules = ruleList(t, data)
	if len(rules) != 2 || rules[0]["principal"] != "tag:deploy" || rules[0]["state"] != "active" || rules[1]["state"] != "expired" || !slices.Equal(strList(data["machine_nodes"]), []string{"node:nABC123"}) {
		t.Fatalf("set: %v", data)
	}
	if err := os.WriteFile(file, []byte(`[{"principal":"tag:deploy","methods":["POST"],"paths":["/x"]}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = runCallersRoot(t, "callers", "set", "web", "--rules-file", file)
	wantCode(t, err, registry.CodeInvalidCallerRule, output.ExitUsage)

	data, err = runCallersRoot(t, "callers", "clear", "web")
	if err != nil {
		t.Fatal(err)
	}
	if data["changed"] != true || data["caller_mode"] != "rules" || len(ruleList(t, data)) != 0 || !slices.Equal(strList(data["machine_nodes"]), []string{"node:nABC123"}) {
		t.Fatalf("clear must keep rules mode and machine nodes: %v", data)
	}
	data, err = runCallersRoot(t, "callers", "clear", "web")
	if err != nil || data["changed"] != false {
		t.Fatalf("second clear: %v %v", data, err)
	}
	stored, err := registry.Load(regPath)
	if err != nil {
		t.Fatal(err)
	}
	if svc := stored.Services[0]; svc.CallerMode != callerpolicy.CallerModeRules || len(svc.Callers) != 0 || len(svc.MachineNodes) != 1 {
		t.Fatalf("stored after clear: %+v", svc)
	}

	entries, err := (mcpaudit.Journal{Path: mcpAuditPath(regPath)}).Read()
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, e := range entries {
		for _, c := range e.Changes {
			actions = append(actions, c.Action+":"+c.App)
		}
	}
	if want := []string{"callers_add:web", "callers_add:web", "callers_set:web", "callers_clear:web"}; !slices.Equal(actions, want) {
		t.Fatalf("audit receipts = %v, want %v (unchanged writes record nothing)", actions, want)
	}
}

func TestCallersWideningNeedsAck(t *testing.T) {
	regPath := callersFixture(t, registry.Service{Name: "web", Type: registry.TypeProxy, Target: "http://localhost:3000"})
	if _, err := runCallersRoot(t, "callers", "add", "web", "--principal", "node:nABC123", "--method", "GET"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		args []string
		code string
		exit int
	}{
		{"mode without ack", []string{"callers", "mode", "web", "legacy"}, registry.CodeAckWidenRequired, output.ExitUsage},
		{"mode while rules exist", []string{"callers", "mode", "web", "legacy", "--ack-widen"}, "conflict", output.ExitConflict},
		{"forget without ack", []string{"callers", "forget-node", "web", "node:nABC123"}, registry.CodeAckWidenRequired, output.ExitUsage},
		{"forget while a rule names it", []string{"callers", "forget-node", "web", "node:nABC123", "--ack-widen"}, "conflict", output.ExitConflict},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before, _ := os.ReadFile(regPath)
			_, err := runCallersRoot(t, c.args...)
			wantCode(t, err, c.code, c.exit)
			if after, _ := os.ReadFile(regPath); !bytes.Equal(before, after) {
				t.Fatal("refused widening changed the registry")
			}
		})
	}
	if _, err := runCallersRoot(t, "callers", "mode", "web", "rules", "--ack-widen"); err == nil {
		t.Fatal("mode rules accepted")
	}
	if _, err := runCallersRoot(t, "callers", "clear", "web"); err != nil {
		t.Fatal(err)
	}
	data, err := runCallersRoot(t, "callers", "forget-node", "web", "node:nABC123", "--ack-widen")
	if err != nil || data["changed"] != true || len(strList(data["machine_nodes"])) != 0 || data["caller_mode"] != "rules" {
		t.Fatalf("forget-node after clear: %v %v", data, err)
	}
	data, err = runCallersRoot(t, "callers", "mode", "web", "legacy", "--ack-widen")
	if err != nil || data["changed"] != true || data["caller_mode"] != "legacy" {
		t.Fatalf("mode legacy after clear: %v %v", data, err)
	}
	entries, _ := (mcpaudit.Journal{Path: mcpAuditPath(regPath)}).Read()
	var got []string
	for _, e := range entries {
		for _, c := range e.Changes {
			got = append(got, c.Action+":"+c.Subject)
		}
	}
	if !slices.Contains(got, "callers_forget_node:node:nABC123") || !slices.Contains(got, "callers_mode_legacy:") {
		t.Fatalf("widening receipts missing: %v", got)
	}
}

func TestCallersLegacyTagMigration(t *testing.T) {
	regPath := callersFixture(t,
		registry.Service{Name: "mixed", Type: registry.TypeProxy, Target: "http://localhost:3000", AllowedUsers: []string{"alice@example.com", "tag:old", "tag:ci"}},
		registry.Service{Name: "tagsonly", Type: registry.TypeProxy, Target: "http://localhost:3001", AllowedUsers: []string{"tag:old"}},
	)
	before, _ := os.ReadFile(regPath)
	_, err := runCallersRoot(t, "callers", "add", "mixed", "--principal", "tag:ci", "--method", "GET")
	wantCode(t, err, registry.CodeCallerRulesLegacyTagConflict, output.ExitConflict)
	if after, _ := os.ReadFile(regPath); !bytes.Equal(before, after) {
		t.Fatal("refused migration changed the registry")
	}
	data, err := runCallersRoot(t, "callers", "add", "mixed", "--principal", "tag:ci", "--method", "GET", "--migrate-legacy")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(strList(data["migrated_legacy"]), []string{"tag:old"}) || !slices.Equal(strList(data["dropped_legacy"]), []string{"tag:ci"}) || !strings.Contains(data["message"].(string), "tag:old") || len(ruleList(t, data)) != 2 {
		t.Fatalf("migration must list migrated entries: %v", data)
	}
	_, err = runCallersRoot(t, "callers", "add", "tagsonly", "--principal", "tag:ci", "--method", "GET", "--migrate-legacy")
	wantCode(t, err, registry.CodeCallerRulesLegacyTagConflict, output.ExitConflict)
	entries, _ := (mcpaudit.Journal{Path: mcpAuditPath(regPath)}).Read()
	if len(entries) != 1 || entries[0].Changes[0].Subject != "tag:old" {
		t.Fatalf("migration receipt: %+v", entries)
	}
}

func TestCallersCapabilityGate(t *testing.T) {
	regPath := callersFixture(t, registry.Service{Name: "web", Type: registry.TypeProxy, Target: "http://localhost:3000"})
	before, _ := os.ReadFile(regPath)
	f := &gateFakes{liveID: "pid:1/start:1", snapshot: &tsRuntime.Snapshot{DaemonInstanceID: "pid:1/start:1"}}
	installGateFakes(t, f)
	_, err := runCallersRoot(t, "callers", "add", "web", "--principal", "tag:ci", "--method", "GET")
	wantCode(t, err, codeDaemonUpgradeRequired, output.ExitConflict)
	if !f.lockCalled {
		t.Fatal("callers write bypassed the capability gate")
	}
	if after, _ := os.ReadFile(regPath); !bytes.Equal(before, after) {
		t.Fatal("refused write changed the registry")
	}
	f.snapshot = &tsRuntime.Snapshot{DaemonInstanceID: "pid:1/start:1", Capabilities: []string{callerpolicy.CapabilityCallers}}
	data, err := runCallersRoot(t, "callers", "add", "web", "--principal", "tag:ci", "--method", "GET")
	// The first rule enters rules mode: the node restarts, and says so.
	if err != nil || data["daemon_running"] != true || !strings.Contains(data["message"].(string), "node restarts now") {
		t.Fatalf("capable daemon, first rule: %v %v", data, err)
	}
	data, err = runCallersRoot(t, "callers", "add", "web", "--principal", "tag:deploy", "--method", "GET")
	if err != nil || !strings.Contains(data["message"].(string), "next request without restarting") {
		t.Fatalf("capable daemon, rule edit: %v %v", data, err)
	}
}

func TestCallersMCPScopes(t *testing.T) {
	regPath := callersFixture(t,
		registry.Service{Name: "photos", Type: registry.TypeProxy, Target: "http://localhost:3000"},
		registry.Service{Name: "other", Type: registry.TypeProxy, Target: "http://localhost:3001"},
	)
	paths := mcpSharePaths(t)
	paths.Registry = regPath
	var out bytes.Buffer
	actions := defaultMCPActions(paths, &out)
	call := func(role, tool, args string) (map[string]any, bool) {
		t.Helper()
		a := actions
		if role != "owner" {
			s := mcpscope.Session{Who: "agent", Scope: testRoleScope(role)}
			a.session = &s
		}
		result, err := callMCPTool(context.Background(), a, tool, json.RawMessage(args))
		if err != nil || result == nil || result.IsError {
			return nil, false
		}
		b, _ := json.Marshal(result.StructuredContent)
		var payload map[string]any
		if err := json.Unmarshal(b, &payload); err != nil {
			t.Fatal(err)
		}
		for _, d := range mcpToolDefinitions {
			if d.Name == tool {
				if err := validateMCPJSONSchema(d.OutputSchema, payload, "$"); err != nil {
					t.Fatalf("%s output: %v", tool, err)
				}
			}
		}
		return payload, true
	}
	rules := `[{"principal":"tag:ci","methods":["GET"]}]`
	if _, ok := call("app-operator", "callers_set", `{"app":"photos","rules":`+rules+`}`); ok {
		t.Fatal("callers_set allowed for app-operator")
	}
	for _, app := range []string{"photos", "other"} {
		if data, ok := call("owner", "callers_set", `{"app":"`+app+`","rules":`+rules+`}`); !ok || data["changed"] != true {
			t.Fatalf("owner callers_set %s: %v", app, data)
		}
	}
	if _, ok := call("app-operator", "callers_clear", `{"app":"other"}`); ok {
		t.Fatal("callers_clear allowed outside the operator's apps")
	}
	if _, ok := call("viewer", "callers_clear", `{"app":"photos"}`); ok {
		t.Fatal("callers_clear allowed for viewer")
	}
	if data, ok := call("app-operator", "callers_clear", `{"app":"photos"}`); !ok || data["changed"] != true || data["caller_mode"] != "rules" {
		t.Fatalf("app-operator callers_clear: %v", data)
	}
	data, ok := call("viewer", "callers_list", `{}`)
	if !ok {
		t.Fatal("viewer callers_list denied")
	}
	if services := data["services"].([]any); len(services) != 1 || services[0].(map[string]any)["app"] != "photos" {
		t.Fatalf("scoped callers_list leaked apps: %v", data)
	}
	if _, ok := call("viewer", "callers_list", `{"app":"other"}`); ok {
		t.Fatal("scoped callers_list of another app allowed")
	}
	if data, ok := call("owner", "callers_list", `{}`); !ok || len(data["services"].([]any)) != 2 {
		t.Fatalf("owner callers_list: %v", data)
	}
	for _, tool := range []string{"callers_mode", "callers_forget_node"} {
		if _, ok := call("owner", tool, `{"app":"photos"}`); ok {
			t.Fatalf("%s must not exist over MCP", tool)
		}
	}
}

func TestAccessExplainCallerDecision(t *testing.T) {
	regPath := callersFixture(t,
		registry.Service{Name: "web", Type: registry.TypeProxy, Target: "http://localhost:3000"},
		registry.Service{Name: "plain", Type: registry.TypeProxy, Target: "http://localhost:3001"},
	)
	if _, err := runCallersRoot(t, "callers", "add", "web", "--principal", "tag:ci", "--method", "GET", "--path", "/api/"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, caller, method, path string
		machine                    bool
		rule, reason               string
	}{
		{"allowed", "tag:ci", "GET", "/api/items", true, "1", ""},
		{"method", "tag:ci", "POST", "/api/items", true, "", callerpolicy.ReasonMethodNotAllowed},
		{"path prefix", "tag:ci", "GET", "/admin", true, "", callerpolicy.ReasonPathNotAllowed},
		{"noncanonical", "tag:ci", "GET", "/api/%2e%2e/admin", false, "", callerpolicy.ReasonPathNoncanonical},
		{"unnamed tag", "tag:other", "GET", "/api/items", true, "", callerpolicy.ReasonNoGrant},
		{"untagged node is a person", "node:nXYZ", "GET", "/api/items", false, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			data, err := runCallersRoot(t, "access", "explain", "web", "--caller", c.caller, "--method", c.method, "--path", c.path)
			if err != nil {
				t.Fatal(err)
			}
			d := data["caller_decision"].(map[string]any)
			if d["rule"] != c.rule || d["reason"] != c.reason || (c.reason != callerpolicy.ReasonPathNoncanonical && d["machine"] != c.machine) {
				t.Fatalf("decision = %v", d)
			}
			callers := data["tslink_local_enforcement"].(map[string]any)["callers"].(map[string]any)
			if callers["mode"] != "rules" || callers["rules"] != float64(1) || len(callers["notes"].([]any)) != len(accessCallerNotes) {
				t.Fatalf("callers summary = %v", callers)
			}
		})
	}
	data, err := runCallersRoot(t, "access", "explain", "plain")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := data["caller_decision"]; ok {
		t.Fatalf("caller_decision without a query: %v", data)
	}
	if _, ok := data["tslink_local_enforcement"].(map[string]any)["callers"]; ok {
		t.Fatalf("callers on a service without caller fields: %v", data)
	}
	if _, err := runCallersRoot(t, "access", "explain", "web", "--caller", "tag:ci", "--path", "/"); err == nil {
		t.Fatal("caller query without --method accepted")
	}
	if _, err := runCallersRoot(t, "access", "explain", "web", "--caller", "alice@example.com", "--method", "GET", "--path", "/"); err == nil {
		t.Fatal("person login accepted as a caller principal")
	}

	paths := mcpSharePaths(t)
	paths.Registry = regPath
	var out bytes.Buffer
	actions := defaultMCPActions(paths, &out)
	s := mcpscope.Session{Who: "agent", Scope: testRoleScope("viewer")}
	s.Scope.Apps = []string{"web"}
	actions.session = &s
	result, err := callMCPTool(context.Background(), actions, "access_explain", json.RawMessage(`{"service":"web","caller":"tag:ci","method":"POST","path":"/api/x"}`))
	if err != nil || result.IsError {
		t.Fatalf("scoped access_explain with caller: %v %v", result, err)
	}
	b, _ := json.Marshal(result.StructuredContent)
	if !strings.Contains(string(b), `"reason":"method_not_allowed"`) {
		t.Fatalf("scoped access_explain lost caller_decision: %s", b)
	}
}
