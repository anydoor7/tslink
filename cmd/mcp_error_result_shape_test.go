package cmd

import (
	"context"
	"encoding/json"
	"github.com/anydoor7/tslink/internal/accesslog"
	"strings"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/errcode"
	"github.com/anydoor7/tslink/internal/mcpaudit"
	"github.com/anydoor7/tslink/internal/output"
	"github.com/anydoor7/tslink/internal/registry"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpToolMinimalArguments is one valid call per tool, so a test can reach
// each tool's action.
var mcpToolMinimalArguments = map[string]string{
	"extend":              `{"service":"web","for":"1h"}`,
	"access_log":          `{}`,
	"access_summary":      `{}`,
	"portal_enable":       `{"owner":"owner"}`,
	"portal_disable":      `{}`,
	"portal_route_add":    `{"app":"web"}`,
	"portal_route_remove": `{"app":"web"}`,
	"portal_route_list":   `{}`,
	"people_grant":        `{"who":"alice","app":"web","for":"1h"}`,
	"people_revoke":       `{"who":"alice","app":"web"}`,
	"app_restart":         `{"app":"web"}`,
	"health":              `{}`,
	"health_set":          `{"app":"web","path":"/health"}`,
	"limits_set":          `{"app":"web","max_body":"64MiB"}`,
	"callers_list":        `{}`,
	"callers_set":         `{"app":"web","rules":[{"principal":"tag:ci","methods":["GET"]}]}`,
	"callers_clear":       `{"app":"web"}`,
	"mcp_audit":           `{}`,
	"guest_create":        `{"app":"web","for":"1h"}`, "guest_list": `{}`, "guest_show": `{"id":"guest-id"}`, "guest_revoke": `{"id":"guest-id"}`,
	"requests_list": `{}`, "requests_approve": `{"id":"1","for":"8h"}`, "requests_deny": `{"id":"1"}`,
	"people_add":     `{"who":"alice","apps":["web"]}`,
	"people_update":  `{"who":"alice","apps":["web"]}`,
	"people_list":    `{}`,
	"people_remove":  `{"who":"alice"}`,
	"share":          `{"target":"3000"}`,
	"add":            `{"name":"web","type":"proxy","target":"http://localhost:3000"}`,
	"list":           `{}`,
	"unshare":        `{"name":"web"}`,
	"status":         `{}`,
	"url":            `{"name":"web"}`,
	"tags_list":      `{}`,
	"tags_set":       `{"service":"web","tag":"tag:web"}`,
	"access_explain": `{"service":"web"}`,
	"doctor":         `{}`,
	"logs":           `{}`,
	"invite_user":    `{"email":"alice@example.com"}`,
	"invite_device":  `{"service":"web","email":"alice@example.com"}`,
	"invite_list":    `{}`,
	"invite_revoke":  `{"kind":"user","invite_id":"1"}`,
	"invite_resend":  `{"kind":"user","invite_id":"1"}`,
	"apps_detect":    `{}`,
	"recipe_list":    `{}`,
	"recipe_plan":    `{"recipe_id":"jellyfin"}`,
	"recipe_apply":   `{"recipe_id":"jellyfin"}`,
	"template_list":  `{}`,
	"template_plan":  `{"name":"x"}`,
	"template_apply": `{"name":"x"}`,
	"blocks_list":    `{"apps":["web"]}`,
	"isolate":        `{"principal":"tag:agent","apps":["web"],"reason":"test"}`,
	"freeze":         `{"apps":["web"],"reason":"test"}`,
	"unblock":        `{"id":"b_test"}`,
}

// mcpRefusal is what every action of refusingMCPActions returns: a stable
// code, next steps and structured data, the whole failure object.
func mcpRefusal(tool string) error {
	return &registry.StableCodeError{
		Code: registry.CodeURLNotReady,
		Next: []string{"tslink status --json"},
		Err:  output.ErrConflictWithData("refused by "+tool, map[string]any{"tool": tool}),
	}
}

func refusingMCPActions() mcpActions {
	return mcpActions{
		portalRouteList: func() (any, error) { return nil, mcpRefusal("portal_route_list") },
		portalRouteChange: func(_ context.Context, _ portalRouteArguments, remove bool) (any, error) {
			name := "portal_route_add"
			if remove {
				name = "portal_route_remove"
			}
			return nil, mcpRefusal(name)
		},
		guest: func(_ context.Context, name string, _ guestArguments) (any, error) { return nil, mcpRefusal(name) },
		accessLog: func(accessLogArguments) (accesslog.Result, error) {
			return accesslog.Result{}, mcpRefusal("access_log")
		},
		accessSummary: func(accessLogArguments) (accesslog.Summary, error) {
			return accesslog.Summary{}, mcpRefusal("access_summary")
		},
		requestsList: func(context.Context) (any, error) { return nil, mcpRefusal("requests_list") },
		requestsDecide: func(_ context.Context, _ requestDecisionArguments, approve bool) (any, error) {
			name := "requests_deny"
			if approve {
				name = "requests_approve"
			}
			return nil, mcpRefusal(name)
		},
		extend: func(context.Context, extendArguments) (any, error) { return nil, mcpRefusal("extend") },
		portalChange: func(_ context.Context, _ portalArguments, enable bool) (any, error) {
			name := "portal_disable"
			if enable {
				name = "portal_enable"
			}
			return nil, mcpRefusal(name)
		},
		personApp: func(_ context.Context, _, _, _ string, revoke, ackNever bool) (any, error) {
			name := "people_grant"
			if revoke {
				name = "people_revoke"
			}
			return nil, mcpRefusal(name)
		},
		appRestart:   func(context.Context, string) (any, error) { return nil, mcpRefusal("app_restart") },
		healthSet:    func(context.Context, healthSetArguments) (any, error) { return nil, mcpRefusal("health_set") },
		limitsSet:    func(context.Context, limitsSetArguments) (any, error) { return nil, mcpRefusal("limits_set") },
		callersList:  func(callersListArguments) (any, error) { return nil, mcpRefusal("callers_list") },
		callersSet:   func(context.Context, callersSetArguments) (any, error) { return nil, mcpRefusal("callers_set") },
		callersClear: func(context.Context, string) (any, error) { return nil, mcpRefusal("callers_clear") },
		auditRead:    func() ([]mcpaudit.Entry, error) { return nil, mcpRefusal("mcp_audit") },
		peopleChange: func(_ context.Context, _ peopleArguments, update bool) (any, error) {
			name := "people_add"
			if update {
				name = "people_update"
			}
			return nil, mcpRefusal(name)
		},
		peopleList:   func() (any, error) { return nil, mcpRefusal("people_list") },
		peopleRemove: func(context.Context, string, map[string]string) (any, error) { return nil, mcpRefusal("people_remove") },
		share:        func(context.Context, shareRequest) (ShareResult, error) { return ShareResult{}, mcpRefusal("share") },
		add:          func(context.Context, AddParams, bool) (any, error) { return nil, mcpRefusal("add") },
		list:         func(ctx context.Context) (any, error) { return nil, mcpRefusal("list") },
		unshare: func(context.Context, string) (any, error) {
			return nil, mcpRefusal("unshare")
		},
		status: func(ctx context.Context) (any, error) { return nil, mcpRefusal("status") },
		url: func(context.Context, string, time.Duration) (any, error) {
			return nil, mcpRefusal("url")
		},
		tagsList:      func() (any, error) { return nil, mcpRefusal("tags_list") },
		tagsSet:       func(context.Context, string, string) (any, error) { return nil, mcpRefusal("tags_set") },
		accessExplain: func(accessExplainArguments) (any, error) { return nil, mcpRefusal("access_explain") },
		doctor:        func(context.Context, bool) (any, error) { return nil, mcpRefusal("doctor") },
		logs:          func(mcpLogsArguments) (any, error) { return nil, mcpRefusal("logs") },
		inviteUser: func(context.Context, string, string, bool) (any, error) {
			return nil, mcpRefusal("invite_user")
		},
		inviteDevice: func(context.Context, mcpInviteDeviceArguments) (any, error) {
			return nil, mcpRefusal("invite_device")
		},
		inviteList:   func(context.Context, bool) (any, error) { return nil, mcpRefusal("invite_list") },
		inviteRevoke: func(context.Context, string, string) (any, error) { return nil, mcpRefusal("invite_revoke") },
		inviteResend: func(context.Context, string, string) (any, error) { return nil, mcpRefusal("invite_resend") },
		appsDetect:   func(context.Context) (any, error) { return nil, mcpRefusal("apps_detect") },
		recipeList:   func() (any, error) { return nil, mcpRefusal("recipe_list") },
		recipeApply: func(_ context.Context, _ recipeRequest, dry bool) (any, error) {
			name := "recipe_apply"
			if dry {
				name = "recipe_plan"
			}
			return nil, mcpRefusal(name)
		},
		templateList: func() (any, error) { return nil, mcpRefusal("template_list") },
		templatePlan: func(string) (any, error) { return nil, mcpRefusal("template_plan") },
		templateApply: func(context.Context, string, bool) (any, error) {
			return nil, mcpRefusal("template_apply")
		},
		blocksList: func(blocksListArguments) (any, error) { return nil, mcpRefusal("blocks_list") },
		isolate:    func(context.Context, isolateArguments) (any, error) { return nil, mcpRefusal("isolate") },
		freeze:     func(context.Context, freezeArguments) (any, error) { return nil, mcpRefusal("freeze") },
		unblock:    func(context.Context, unblockArguments) (any, error) { return nil, mcpRefusal("unblock") },
	}
}

// decodeMCPFailureText decodes the failure object an error result's text
// carries.
func decodeMCPFailureText(t *testing.T, text string) map[string]any {
	t.Helper()
	var failure map[string]any
	if err := json.Unmarshal([]byte(text), &failure); err != nil {
		t.Fatalf("error text %q is not a failure object: %v", text, err)
	}
	return failure
}

// mcpToolResultFailure reads an in-process tool error result the way a client
// does: the failure object from its text, and the exit its stable code
// produces, as the CLI envelope would carry it.
func mcpToolResultFailure(t *testing.T, result *mcp.CallToolResult) output.Result {
	t.Helper()
	if result == nil || !result.IsError || result.StructuredContent != nil || len(result.Content) != 1 {
		t.Fatalf("result = %+v, want an error result with one text item and no structuredContent", result)
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content = %T, want text", result.Content[0])
	}
	var object output.ErrorObject
	if err := json.Unmarshal([]byte(text.Text), &object); err != nil {
		t.Fatalf("error text %q is not a failure object: %v", text.Text, err)
	}
	return output.Result{OK: false, Code: errcode.ExitFor(object.Code), Error: &object}
}

// mcpToolErrorFailure checks one tools/call answer is a tool error result
// without structuredContent, and returns the failure object its text carries.
func mcpToolErrorFailure(t *testing.T, tool, arguments string, actions mcpActions) map[string]any {
	t.Helper()
	call := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + arguments + `}}`
	frame := mcpFrameByID(t, decodeMCPResponses(t, runMCPSession(t, initializedMCPInput(call), actions)), float64(2))
	if frame["error"] != nil {
		t.Fatalf("%s %s: protocol error %+v, want a tool result", tool, arguments, frame["error"])
	}
	result, _ := frame["result"].(map[string]any)
	if result == nil || result["isError"] != true {
		t.Fatalf("%s %s: result %+v, want isError", tool, arguments, frame)
	}
	if structured, present := result["structuredContent"]; present {
		t.Fatalf("%s %s: error result carries structuredContent %v, which no closed output schema admits", tool, arguments, structured)
	}
	content, _ := result["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("%s %s: content = %+v, want one text item", tool, arguments, result["content"])
	}
	text, _ := content[0].(map[string]any)["text"].(string)
	var failure map[string]any
	if err := json.Unmarshal([]byte(text), &failure); err != nil {
		t.Fatalf("%s %s: error text %q is not a failure object: %v", tool, arguments, text, err)
	}
	return failure
}

// TestMCPRefusalsReachEveryClientIntact is A3-1: every refusal came back with
// structuredContent {ok, code, error}, which matches none of the closed output
// schemas, so a client that validates it (the TypeScript SDK's whole v1 line)
// threw away the refusal; and the text the model reads held only the message.
// Now an error result has no structuredContent, and its text is the whole
// failure object: code, message, next and data.
func TestMCPRefusalsReachEveryClientIntact(t *testing.T) {
	actions := refusingMCPActions()
	for _, tool := range mcpToolDefinitions {
		arguments, ok := mcpToolMinimalArguments[tool.Name]
		if !ok {
			t.Fatalf("no minimal arguments for tool %s", tool.Name)
		}
		t.Run(tool.Name, func(t *testing.T) {
			failure := mcpToolErrorFailure(t, tool.Name, arguments, actions)
			refusalTool := tool.Name
			if refusalTool == "health" {
				refusalTool = "status"
			}
			if failure["code"] != registry.CodeURLNotReady {
				t.Fatalf("failure code = %v, want %s: %v", failure["code"], registry.CodeURLNotReady, failure)
			}
			if message, _ := failure["message"].(string); !strings.Contains(message, "refused by "+refusalTool) {
				t.Fatalf("failure message = %v", failure["message"])
			}
			if next, _ := failure["next"].([]any); len(next) != 1 || next[0] != "tslink status --json" {
				t.Fatalf("failure next = %v", failure["next"])
			}
			if data, _ := failure["data"].(map[string]any); data["tool"] != refusalTool {
				t.Fatalf("failure data = %v", failure["data"])
			}
		})
	}
	if len(mcpToolMinimalArguments) != len(mcpToolDefinitions) {
		t.Fatalf("minimal arguments cover %d tools, the server declares %d", len(mcpToolMinimalArguments), len(mcpToolDefinitions))
	}
}

// TestMCPArgumentErrorsAreToolErrorsThatNameTheField: arguments that do not
// fit a tool's schema used to be the JSON-RPC error "Invalid share arguments",
// which dropped the decoder's reason. The MCP specification classes input
// validation errors as tool execution errors a model can correct, so they are
// usage_error tool results naming the field.
func TestMCPArgumentErrorsAreToolErrorsThatNameTheField(t *testing.T) {
	actions := fakeMCPActions()
	cases := []struct {
		tool, arguments, field string
	}{
		{"share", `{"target":"3000","ephemral":true}`, `"ephemral"`},
		{"share", `{"target":"3000","ephemeral":"true"}`, "ephemeral"},
		{"share", `{}`, "target"},
		{"add", `{"type":"proxy","target":"http://localhost:3000"}`, "name"},
		{"url", `{"name":"web","wait":5}`, "wait"},
		{"invite_revoke", `{"invite_id":"1"}`, "kind"},
	}
	for _, tc := range cases {
		failure := mcpToolErrorFailure(t, tc.tool, tc.arguments, actions)
		if failure["code"] != output.StableErrorCode(output.ExitUsage) {
			t.Errorf("%s %s: code = %v, want usage_error", tc.tool, tc.arguments, failure["code"])
		}
		if message, _ := failure["message"].(string); !strings.Contains(message, tc.field) || !strings.Contains(message, tc.tool) {
			t.Errorf("%s %s: message %q does not name the tool and %s", tc.tool, tc.arguments, message, tc.field)
		}
	}
	// Every tool: an unknown argument is named.
	for _, tool := range mcpToolDefinitions {
		arguments := strings.TrimSuffix(mcpToolMinimalArguments[tool.Name], "}")
		if arguments != "{" {
			arguments += ","
		}
		arguments += `"bogus_field":1}`
		failure := mcpToolErrorFailure(t, tool.Name, arguments, actions)
		if message, _ := failure["message"].(string); failure["code"] != "usage_error" || !strings.Contains(message, "bogus_field") {
			t.Errorf("%s with an unknown argument: failure = %v", tool.Name, failure)
		}
	}
}
