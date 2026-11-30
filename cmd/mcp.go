package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/anydoor7/tslink/internal/accesslog"
	"github.com/anydoor7/tslink/internal/config"
	"github.com/anydoor7/tslink/internal/duration"
	"github.com/anydoor7/tslink/internal/health"
	"github.com/anydoor7/tslink/internal/mcpaudit"
	"github.com/anydoor7/tslink/internal/mcpscope"
	"github.com/anydoor7/tslink/internal/output"
	"github.com/anydoor7/tslink/internal/recipes"
	"github.com/anydoor7/tslink/internal/registry"
	tsRuntime "github.com/anydoor7/tslink/internal/runtime"
	"github.com/anydoor7/tslink/internal/tailapi"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
	"path/filepath"
)

const (
	// mcpProtocolVersion is the newest MCP revision this server speaks. It is
	// the current spec revision, which replaced the session-oriented remote
	// transport with a stateless one and moved version negotiation into each
	// request's _meta; the initialize handshake it deprecates is still served
	// for older clients.
	mcpProtocolVersion = "2026-07-28"
	// mcpLegacyHandshakeVersion is what the deprecated initialize handshake
	// settles on when the client asks for a revision this server does not know.
	// A client that already speaks mcpProtocolVersion does not send initialize
	// at all, so the handshake never reports it.
	mcpLegacyHandshakeVersion = "2025-11-25"
	// mcpMaxRecordBytes bounds one newline-delimited record. See
	// mcpRecordLimitReader for why the bound exists rather than what it frames.
	mcpMaxRecordBytes = 1024 * 1024
	// mcpMaxURLWait caps the url tool's wait, the only tool wait a caller
	// chooses. Every other tool wait is fixed and shorter, so this is also the
	// longest a legitimate call may keep `tslink mcp` busy.
	mcpMaxURLWait = 5 * time.Minute
)

var (
	// mcpEOFWatchdogDelay bounds how long calls still running after stdin ends
	// may keep the process alive: the longest legitimate tool wait plus a
	// minute. A call past it is stuck, not slow, so it is cancelled.
	mcpEOFWatchdogDelay = mcpMaxURLWait + time.Minute
	// mcpCancelGrace is how long a cancelled session waits for its handlers to
	// return before giving up on them.
	mcpCancelGrace = 5 * time.Second
	// mcpWriteGrace is how long a returning session waits for a write to out
	// already in progress. A write past it is blocked, typically because the
	// client stopped reading stdout, and is left behind.
	mcpWriteGrace = 5 * time.Second
)

// errMCPEOFWatchdog ends a session whose calls were still running
// mcpEOFWatchdogDelay after end of input.
var errMCPEOFWatchdog = errors.New("in-flight MCP calls did not finish after end of input")

// mcpSupportedProtocolVersions is the revision set this server accepts, newest
// first. It is documented in `tslink mcp --help` and asserted against the SDK's
// own negotiation in TestMCPProtocolVersionSupportMatrix, so it cannot drift
// into being a comment that says something the server does not do.
var mcpSupportedProtocolVersions = []string{
	"2026-07-28",
	"2025-11-25",
	"2025-06-18",
	"2025-03-26",
	"2024-11-05",
}

type mcpToolDefinition struct {
	OwnerOnly    bool           `json:"ownerOnly,omitempty"`
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	InputSchema  map[string]any `json:"inputSchema"`
	OutputSchema map[string]any `json:"outputSchema"`
}

func objectSchema(properties map[string]any, required ...string) map[string]any {
	schema := map[string]any{
		"type":                 "object",
		"properties":           properties,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

// nestedObjectSchema describes a payload branch whose internal shape is the
// CLI's own JSON contract (documented in docs/cli-manifest.json) rather than a
// second copy maintained here. It stays an open object on purpose: closing it
// would mean restating a large struct in two places, and the copy would be the
// one that rots.
func nestedObjectSchema(description string) map[string]any {
	return map[string]any{"type": "object", "description": description}
}

func stringArraySchema() map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
}

var (
	mcpEndpointViewSchema = objectSchema(map[string]any{
		"kind":    map[string]any{"type": "string"},
		"display": map[string]any{"type": "string"},
		"state":   map[string]any{"type": "string"},
		"host":    map[string]any{"type": "string"},
		"port":    map[string]any{"type": "integer"},
	}, "kind", "display", "state")
	mcpExposureViewSchema = objectSchema(map[string]any{
		"kind":    map[string]any{"type": "string"},
		"display": map[string]any{"type": "string"},
		"public":  map[string]any{"type": "boolean"},
	}, "kind", "display", "public")
	mcpSummaryViewSchema = objectSchema(map[string]any{
		"mode":     map[string]any{"type": "string"},
		"count":    map[string]any{"type": "integer", "minimum": 0},
		"entries":  stringArraySchema(),
		"redacted": map[string]any{"type": "boolean"},
	}, "count")
	mcpBackendViewSchema = objectSchema(map[string]any{
		"kind":    map[string]any{"type": "string"},
		"display": map[string]any{"type": "string"},
	}, "kind")
	mcpWarningViewSchema = objectSchema(map[string]any{
		"code":     map[string]any{"type": "string"},
		"severity": map[string]any{"type": "string"},
		"message":  map[string]any{"type": "string"},
		"source":   map[string]any{"type": "string"},
	}, "code", "severity", "message", "source")
	mcpWarningArraySchema = map[string]any{"type": "array", "items": mcpWarningViewSchema}
	mcpServiceViewSchema  = objectSchema(map[string]any{
		"request_limits": mcpRequestLimitsOutputSchema,
		"schema_version": map[string]any{"type": "integer"},
		"name":           map[string]any{"type": "string"},
		"type":           map[string]any{"type": "string", "enum": serviceTypeValues()},
		"endpoint":       mcpEndpointViewSchema,
		"exposure":       mcpExposureViewSchema,
		"tags":           mcpSummaryViewSchema,
		"allow":          mcpSummaryViewSchema,
		"preserve_host":  map[string]any{"type": "boolean", "default": false, "description": "Proxy only: forward this node's trusted canonical external name in Host and X-Forwarded-Host; fail closed if unavailable. Default false keeps upstream Host rewriting."},
		"backend":        mcpBackendViewSchema,
		"funnel":         map[string]any{"type": "boolean"},
		"warnings":       mcpWarningArraySchema,
	}, "schema_version", "name", "type", "endpoint", "exposure", "tags", "allow", "backend")
	mcpRemoteSideEffectPlanSchema = objectSchema(map[string]any{
		"schema_version": map[string]any{"type": "integer"},
		"id":             map[string]any{"type": "string"},
		"operation":      map[string]any{"type": "string"},
		"remote_system":  map[string]any{"type": "string"},
		"mutates":        map[string]any{"type": "boolean"},
		"default":        map[string]any{"type": "string"},
		"opt_in_flag":    map[string]any{"type": "string"},
		"disable_flag":   map[string]any{"type": "string"},
		"resources":      stringArraySchema(),
		"boundaries":     stringArraySchema(),
	}, "schema_version", "id", "operation", "remote_system", "mutates", "default", "resources", "boundaries")
	mcpInviteProperties = map[string]any{
		"grant": nestedObjectSchema("Person grant saved by the common access action."), "access_state": map[string]any{"type": "string"}, "message": map[string]any{"type": "string"},
		"kind":        map[string]any{"type": "string", "enum": []string{tailapi.InviteKindUser, tailapi.InviteKindDevice}},
		"id":          map[string]any{"type": "string"},
		"recipient":   map[string]any{"type": "string"},
		"email":       map[string]any{"type": "string"},
		"emailed":     map[string]any{"type": "boolean"},
		"invite_url":  map[string]any{"type": "string", "description": "Bearer invitation URL. Present only when the invite was created with print_link true or when invite_list was called with show_urls true; anyone holding it can accept the invitation."},
		"role":        map[string]any{"type": "string"},
		"service":     map[string]any{"type": "string"},
		"target_kind": map[string]any{"type": "string", "enum": []string{"app", "gateway"}}, "device_id": map[string]any{"type": "integer"},
		"multi_use":          map[string]any{"type": "boolean"},
		"allow_exit_node":    map[string]any{"type": "boolean"},
		"accepted":           map[string]any{"type": "boolean"},
		"created":            map[string]any{"type": "string"},
		"last_email_sent_at": map[string]any{"type": "string"},
	}
	mcpInviteSchema       = objectSchema(mcpInviteProperties, "kind", "emailed")
	mcpInviteArraySchema  = map[string]any{"type": "array", "items": mcpInviteSchema}
	mcpServiceErrorSchema = objectSchema(map[string]any{
		"code":    map[string]any{"type": "string"},
		"message": map[string]any{"type": "string"},
		"next":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"provision": objectSchema(map[string]any{
			"attempted":     map[string]any{"type": "boolean"},
			"target":        map[string]any{"type": "string"},
			"changed":       map[string]any{"type": "boolean"},
			"reason":        map[string]any{"type": "string"},
			"write_outcome": map[string]any{"type": "string", "enum": []string{tailapi.PolicyWriteNotAttempted, tailapi.PolicyWriteUnchanged, tailapi.PolicyWriteChanged, tailapi.PolicyWriteRejected, tailapi.PolicyWriteUnknown}},
		}, "attempted", "changed", "reason"),
	}, "code", "message")
	mcpDaemonInstalledSchema = func() map[string]any {
		schema := objectSchema(map[string]any{
			"manager": map[string]any{"type": "string", "enum": []string{"launchd", "systemd", "windows-startup", "windows-task-scheduler"}, "description": "The supervisor that now starts TSLink at login or boot."},
			"path":    map[string]any{"type": "string", "description": "The supervisor definition this call wrote."},
			"undo":    map[string]any{"type": "string", "description": "The command that removes it."},
		}, "manager", "path", "undo")
		schema["description"] = "Present only when this call installed TSLink's background service, a persistent OS autostart entry; absent when the service already ran or no_daemon_install was true."
		return schema
	}()
	mcpShareOutputSchema = objectSchema(map[string]any{
		"request_limits":    mcpRequestLimitsOutputSchema,
		"url":               map[string]any{"type": "string"},
		"name":              map[string]any{"type": "string", "minLength": 1, "description": "Actually registered service name, always present on success, including needs_login. Use this name for url and unshare; never guess or fall back to the requested name."},
		"preserve_host":     map[string]any{"type": "boolean", "default": false, "description": "Proxy only: forward this node's trusted canonical external name in Host and X-Forwarded-Host; fail closed if unavailable. Default false keeps upstream Host rewriting."},
		"status":            map[string]any{"type": "string", "enum": []string{shareStatusReady, authStatusNeedsLogin}},
		"auth_url":          map[string]any{"type": "string"},
		"funnel_expires_at": map[string]any{"type": "string", "description": "When the public Funnel of this share stops. Absent when exposure.kind is not public_funnel, and absent for a public_funnel share that never expires. A reused share keeps its own deadline, which can be sooner than the funnel_ttl this call asked for."},
		"funnel_rearmed":    map[string]any{"type": "boolean", "description": "True when the reused share's Funnel deadline had already passed and this call re-armed it with the requested funnel_ttl."},
		"exposure":          mcpExposureViewSchema,
		"warnings":          mcpWarningArraySchema,
		"daemon_installed":  mcpDaemonInstalledSchema,
	}, "name", "status", "exposure")
	mcpListOutputSchema = objectSchema(map[string]any{
		"services": map[string]any{
			"type": "array",
			"items": objectSchema(map[string]any{
				"request_limits":   mcpRequestLimitsOutputSchema,
				"warnings":         mcpWarningArraySchema,
				"health":           nestedObjectSchema("App health observation without response bodies."),
				"node_key":         nestedObjectSchema("Reported node-key expiry; an absent deadline is unknown."),
				"name":             map[string]any{"type": "string"},
				"type":             map[string]any{"type": "string", "enum": serviceTypeValues()},
				"url":              map[string]any{"type": []string{"string", "null"}},
				"url_pending":      map[string]any{"type": "boolean"},
				"state":            map[string]any{"type": "string", "enum": listStateValues()},
				"preserve_host":    map[string]any{"type": "boolean", "default": false, "description": "Proxy only: forward this node's trusted canonical external name in Host and X-Forwarded-Host; fail closed if unavailable. Default false keeps upstream Host rewriting."},
				"funnel_requested": map[string]any{"type": "boolean"},
				"funnel_active":    map[string]any{"type": "boolean"},
				"funnel_state":     map[string]any{"type": "string", "enum": funnelStateValues()},
				// Present only for a service with a Funnel deadline. They were
				// missing while no MCP tool could create one; share and add now
				// can, so a strict client would have started rejecting list.
				"funnel_expires_at": map[string]any{"type": "string"},
				"funnel_remaining":  map[string]any{"type": "string"},
				"error":             mcpServiceErrorSchema,
			}, "name", "type", "url", "url_pending", "state", "funnel_requested", "funnel_active", "funnel_state"),
		},
	}, "services")
	mcpUnshareOutputSchema = objectSchema(map[string]any{
		"name":                   map[string]any{"type": "string"},
		"removed":                map[string]any{"type": "boolean", "description": "Whether this call removed the local registry entry (true) or found the service absent (removed false). The request is idempotent, so both are success, and success does not guarantee tailnet device cleanup: check device_cleaned and device_warning."},
		"device_cleaned":         map[string]any{"type": "boolean"},
		"device_cleanup_skipped": map[string]any{"type": "boolean"},
		"device_skip_reason":     map[string]any{"type": "string"},
		"device_warning":         map[string]any{"type": "string"},
		"node_state_kept_reason": map[string]any{"type": "string", "description": "Why the service's local node state was kept when no other field says so: some of its recorded tailnet nodes were neither deleted nor confirmed absent."},
	}, "name", "removed", "device_cleaned", "device_cleanup_skipped")
	mcpStatusOutputSchema = objectSchema(map[string]any{
		"guest_links": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		"access_log":  nestedObjectSchema("Local access-log health: last_write, drops, size_bytes and error."),
		"portal":      nestedObjectSchema("Home portal state and exact URL."),
		"credentials": nestedObjectSchema("Value-free stored expiry metadata and early warnings; assumed expiry remains identified."),
		"alerts":      nestedObjectSchema("Recent durable alert events; destination is redacted."),
		"services": map[string]any{"type": "array", "items": objectSchema(map[string]any{
			"name":           map[string]any{"type": "string"},
			"status":         map[string]any{"type": "string"},
			"health":         nestedObjectSchema("App health observation without response bodies."),
			"node_key":       nestedObjectSchema("Reported node-key expiry."),
			"authorized":     map[string]any{"type": "boolean", "description": "This service counts toward authorized_service_count: its node runs, or, for a portal-only app, its gateway route runs."},
			"preserve_host":  map[string]any{"type": "boolean", "default": false, "description": "Configured canonical Host policy; absent when registry policy is unknown."},
			"request_limits": mcpRequestLimitsOutputSchema,
			"warnings":       mcpWarningArraySchema,
		}, "name", "status", "health", "node_key")},
		"supervision":              nestedObjectSchema("Verified manager, autostart, restart policy, and diagnostic evidence."),
		"authenticated":            map[string]any{"type": "boolean", "description": "True when at least one service node is authorized on the tailnet, the same fact as node_authorized and the same meaning as in tslink status --json; a stored credential alone (credential_stored) never makes it true."},
		"credential_stored":        map[string]any{"type": "boolean"},
		"node_authorized":          map[string]any{"type": "boolean"},
		"authorized_service_count": map[string]any{"type": "integer", "minimum": 0},
		"daemon_running":           map[string]any{"type": "boolean"},
		"daemon_state":             map[string]any{"type": "string", "enum": []string{daemonStateRunning, daemonStateAbsent, daemonStateUnknown}, "description": "running: a verified daemon runs; absent: no daemon runs for this config directory (no PID file, or its process is gone); unknown: a PID file exists but its process could not be verified either way."},
		"service_count":            map[string]any{"type": "integer", "minimum": 0},
		"status":                   map[string]any{"type": "string"},
		"auth_url":                 map[string]any{"type": "string"},
		"next":                     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
	}, "authenticated", "credential_stored", "node_authorized", "authorized_service_count", "daemon_running", "daemon_state", "service_count")
	mcpAddOutputSchema = objectSchema(map[string]any{
		"requestable":       map[string]any{"type": "boolean"},
		"preserve_host":     map[string]any{"type": "boolean", "default": false, "description": "Proxy only: forward this node's trusted canonical external name in Host and X-Forwarded-Host; fail closed if unavailable. Default false keeps upstream Host rewriting."},
		"request_limits":    mcpRequestLimitsOutputSchema,
		"daemon_running":    map[string]any{"type": "boolean"},
		"auth_url":          map[string]any{"type": "string"},
		"next":              map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"name":              map[string]any{"type": "string"},
		"type":              map[string]any{"type": "string", "enum": serviceTypeValues()},
		"created":           map[string]any{"type": "boolean", "description": "True when this call created the registry entry; false when it replaced an existing entry with the same name."},
		"replaced_fields":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "registry.json fields the replace changed or dropped, sorted; empty when created is true. add sets every field from this call, so a field not given again is dropped."},
		"funnel_expires_at": map[string]any{"type": "string"},
		"funnel_rearmed":    map[string]any{"type": "boolean"},
		"url":               map[string]any{"type": []string{"string", "null"}},
		"url_pending":       map[string]any{"type": "boolean"},
		"endpoint":          mcpEndpointViewSchema,
		"exposure":          mcpExposureViewSchema,
		"warnings":          mcpWarningArraySchema,
		"daemon_installed":  mcpDaemonInstalledSchema,
	}, "name", "type", "created", "replaced_fields", "funnel_rearmed", "url", "url_pending", "endpoint", "exposure")
	mcpURLOutputSchema = objectSchema(map[string]any{
		"portal_url": map[string]any{"type": "string"},
		"name":       map[string]any{"type": "string"},
		"url":        map[string]any{"type": "string"},
		"state":      map[string]any{"type": "string"},
	}, "name", "url", "state")
	mcpTagsListOutputSchema = objectSchema(map[string]any{
		"services": map[string]any{
			"type": "array",
			"items": objectSchema(map[string]any{
				"name": map[string]any{"type": "string"},
				"tags": map[string]any{"type": []string{"array", "null"}, "items": map[string]any{"type": "string"}},
			}, "name", "tags"),
		},
	}, "services")
	mcpTagsSetOutputSchema = objectSchema(map[string]any{
		"service": map[string]any{"type": "string"},
		"tags":    stringArraySchema(),
	}, "service", "tags")
	mcpAccessExplainOutputSchema = objectSchema(map[string]any{
		"schema_version":           map[string]any{"type": "integer"},
		"service":                  map[string]any{"type": "string"},
		"summary":                  map[string]any{"type": "string"},
		"tslink_known":             nestedObjectSchema("What the local registry records: service type, endpoint, exposure, tags, redacted allow-list, backend, and target loopback classification."),
		"tslink_local_enforcement": nestedObjectSchema("Which TSLink HTTP enforcement applies, its failure mode, and whether public Funnel exposure is configured."),
		"external_policy_unknown":  nestedObjectSchema("Layers this command does not evaluate: tailnet membership, ACL/grants, sharing, tag ownership, Funnel policy."),
		"backend_auth_assumption":  nestedObjectSchema("Backend application, database and SSH authentication are outside TSLink and are not proven here."),
		"caller_decision":          nestedObjectSchema("What-if caller gate verdict: machine, admitting rule ordinal, denial reason; present only with caller, method and path."),
	}, "schema_version", "service", "summary", "tslink_known", "tslink_local_enforcement", "external_policy_unknown", "backend_auth_assumption")
	mcpDoctorOutputSchema = objectSchema(map[string]any{
		"guest_links":      map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		"access_log":       nestedObjectSchema("Local access-log health: last_write, drops, size_bytes and error."),
		"portal":           nestedObjectSchema("Home portal state and exact URL."),
		"node_keys":        map[string]any{"type": []string{"object", "null"}, "additionalProperties": true},
		"credentials":      nestedObjectSchema("Stored credential expiry with metadata provenance."),
		"alerts":           nestedObjectSchema("Recent alert events and masked notifier status."),
		"supervision":      nestedObjectSchema("Verified OS supervision, autostart, restart policy, and diagnostic evidence."),
		"schema_version":   map[string]any{"type": "integer"},
		"execution_status": map[string]any{"type": "string"},
		"status":           map[string]any{"type": "string"},
		"health_status":    map[string]any{"type": "string"},
		"health_exit_code": map[string]any{"type": "integer", "description": "Exit code `tslink doctor` would return for this health status. It is reported, not applied: the tool result itself is successful."},
		"counts":           nestedObjectSchema("Service count plus finding counts by severity."),
		"paths":            nestedObjectSchema("Resolved config, registry, runtime snapshot, auth handoff and PID paths."),
		"credential_mode":  map[string]any{"type": "string"},
		"credential_tier":  map[string]any{"type": "string"},
		"daemon":           nestedObjectSchema("Whether the local TSLink daemon is running, and its PID when it is."),
		"runtime_snapshot": nestedObjectSchema("Freshness classification of runtime.json against the current daemon and registry fingerprint."),
		"tailscale_ssh":    nestedObjectSchema("Tailscale SSH enablement for this node, read from the local Tailscale client: state is enabled, disabled, or unknown, and acl_rule_required records that a tailnet ACL ssh rule is also needed. Informational only; it never changes health_status or health_exit_code."),
		"findings": map[string]any{
			"type": "array",
			"items": objectSchema(map[string]any{
				"code":     map[string]any{"type": "string"},
				"severity": map[string]any{"type": "string"},
				"area":     map[string]any{"type": "string"},
				"message":  map[string]any{"type": "string"},
				"service":  map[string]any{"type": "string"},
				"evidence": nestedObjectSchema("Redacted string evidence for this finding; credential material and URLs are replaced before it is emitted."),
			}, "code", "severity", "area", "message"),
		},
	}, "schema_version", "execution_status", "status", "health_status", "health_exit_code", "counts", "paths", "credential_mode", "credential_tier", "daemon", "runtime_snapshot", "tailscale_ssh", "findings")
	mcpLogsOutputSchema = objectSchema(map[string]any{
		"source":           map[string]any{"type": "string", "enum": []string{"err", "out"}},
		"file":             map[string]any{"type": "string"},
		"level":            map[string]any{"type": "string"},
		"since":            map[string]any{"type": "string", "description": "The requested window as a duration."},
		"since_at":         map[string]any{"type": "string", "description": "Absolute cutoff the window resolved to, in the daemon's clock."},
		"lines":            stringArraySchema(),
		"count":            map[string]any{"type": "integer", "minimum": 0},
		"matched":          map[string]any{"type": "integer", "minimum": 0, "description": "Lines passing the level and time filters before the line and byte bounds; compare with count to see how much was cut."},
		"truncated":        map[string]any{"type": "boolean", "description": "True when lines is not the whole of what matched."},
		"truncated_reason": map[string]any{"type": "string", "enum": []string{mcpLogsTruncatedByLines, mcpLogsTruncatedByBytes}, "description": "Which bound cut the answer: line_limit is the last argument, byte_limit is the response size ceiling."},
		"redacted":         map[string]any{"type": "boolean", "description": "Constant true. Credential material, Tailscale login and invitation URLs, and email addresses are replaced before the lines are returned, so they are not byte-identical to the file on disk."},
	}, "source", "file", "since", "since_at", "lines", "count", "matched", "truncated", "redacted")
	mcpInviteCreateOutputSchema = objectSchema(mergeSchemaProperties(mcpInviteProperties, map[string]any{
		"remote_side_effect_plan": mcpRemoteSideEffectPlanSchema,
	}), "kind", "emailed", "remote_side_effect_plan")
	mcpInviteListOutputSchema = objectSchema(map[string]any{
		"complete":       map[string]any{"type": "boolean", "description": "False when at least one TSLink-owned device could not be checked; device_targets carries the per-service reason."},
		"user_invites":   mcpInviteArraySchema,
		"device_invites": mcpInviteArraySchema,
		"device_targets": map[string]any{
			"type": "array",
			"items": objectSchema(map[string]any{
				"service":     map[string]any{"type": "string"},
				"checked":     map[string]any{"type": "boolean"},
				"target_kind": map[string]any{"type": "string", "enum": []string{"app", "gateway"}}, "invite_count": map[string]any{"type": "integer", "minimum": 0},
				"error": objectSchema(map[string]any{
					"code":    map[string]any{"type": "string"},
					"message": map[string]any{"type": "string"},
					"next":    stringArraySchema(),
				}, "code", "message"),
			}, "service", "checked", "invite_count"),
		},
		"count": map[string]any{"type": "integer", "minimum": 0},
	}, "complete", "user_invites", "device_invites", "device_targets", "count")
	mcpInviteRevokeOutputSchema = objectSchema(map[string]any{
		"kind":                    map[string]any{"type": "string", "enum": []string{tailapi.InviteKindUser, tailapi.InviteKindDevice}},
		"id":                      map[string]any{"type": "string"},
		"service":                 map[string]any{"type": "string"},
		"revoked":                 map[string]any{"type": "boolean"},
		"remote_side_effect_plan": mcpRemoteSideEffectPlanSchema,
	}, "kind", "id", "revoked", "remote_side_effect_plan")
	mcpInviteResendOutputSchema = objectSchema(map[string]any{
		"kind":                    map[string]any{"type": "string", "enum": []string{tailapi.InviteKindUser, tailapi.InviteKindDevice}},
		"id":                      map[string]any{"type": "string"},
		"recipient":               map[string]any{"type": "string"},
		"email":                   map[string]any{"type": "string"},
		"emailed":                 map[string]any{"type": "boolean"},
		"service":                 map[string]any{"type": "string"},
		"remote_side_effect_plan": mcpRemoteSideEffectPlanSchema,
	}, "kind", "id", "email", "emailed", "remote_side_effect_plan")
	mcpTemplateListOutputSchema = objectSchema(map[string]any{
		"schema_version": map[string]any{"type": "integer"},
		"templates": map[string]any{
			"type": "array",
			"items": objectSchema(map[string]any{
				"name":          map[string]any{"type": "string"},
				"summary":       map[string]any{"type": "string"},
				"service_count": map[string]any{"type": "integer", "minimum": 0},
			}, "name", "summary", "service_count"),
		},
		"count": map[string]any{"type": "integer", "minimum": 0},
	}, "schema_version", "templates", "count")
	mcpTemplatePlanOutputSchema = objectSchema(map[string]any{
		"schema_version": map[string]any{"type": "integer"},
		"name":           map[string]any{"type": "string"},
		"summary":        map[string]any{"type": "string"},
		"dry_run":        map[string]any{"type": "boolean"},
		"applied":        map[string]any{"type": "boolean", "description": "True only when the registry was written; template_plan always reports false."},
		"services": map[string]any{
			"type": "array",
			"items": objectSchema(map[string]any{
				"name":    map[string]any{"type": "string"},
				"action":  map[string]any{"type": "string", "enum": []string{templateActionCreate, templateActionCreated, templateActionSkipExisting}},
				"message": map[string]any{"type": "string"},
				"service": mcpServiceViewSchema,
			}, "name", "action", "service"),
		},
		"created": map[string]any{"type": "integer", "minimum": 0},
		"skipped": map[string]any{"type": "integer", "minimum": 0},
	}, "schema_version", "name", "summary", "dry_run", "applied", "services", "created", "skipped")
	mcpTemplateApplyOutputSchema = objectSchema(mergeSchemaProperties(
		mcpTemplatePlanOutputSchema["properties"].(map[string]any),
		map[string]any{"daemon_installed": mcpDaemonInstalledSchema},
	), "schema_version", "name", "summary", "dry_run", "applied", "services", "created", "skipped")
)

// mergeSchemaProperties copies base and overlays extra, so a schema built from
// an embedded struct's properties cannot mutate the map the embedded schema
// itself uses.
func mergeSchemaProperties(base, extra map[string]any) map[string]any {
	merged := make(map[string]any, len(base)+len(extra))
	for name, schema := range base {
		merged[name] = schema
	}
	for name, schema := range extra {
		merged[name] = schema
	}
	return merged
}

// mcpHints states all four MCP behaviour hints. Each is set explicitly: an
// absent destructiveHint or openWorldHint defaults to true in the
// specification, which would mark every read-only tool destructive.
func mcpHints(readOnly, destructive, idempotent, openWorld bool) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{ReadOnlyHint: readOnly, DestructiveHint: &destructive, IdempotentHint: idempotent, OpenWorldHint: &openWorld}
}

// mcpToolHints are the tools' behaviour hints, a static table a reviewer can
// read in one place.
//
//   - Read-only tools only read local files, the runtime snapshot, or the
//     Tailscale API; a test calls each and checks nothing on disk changed.
//   - Destructive tools can remove or overwrite: unshare deletes a service,
//     its tailnet device and its node state; add and tags_set replace an
//     existing service's definition or tags; invite_revoke cancels an
//     invitation for good. share, template_apply and the invitations only add.
//   - Idempotent tools reach the same state when repeated with the same
//     arguments: tags_set replaces the same tags, template_apply skips what
//     exists, unshare and invite_revoke find the thing gone. add renews an
//     explicit Funnel deadline and share can re-arm an expired Funnel, so
//     neither is idempotent. Each invite_user, invite_device and invite_resend
//     call sends another email.
//   - Open-world tools reach beyond this machine: the tailnet and its nodes,
//     the Tailscale API, the public internet through Funnel, or (doctor with
//     probe_external) external endpoints.
var mcpToolHints = map[string]*mcp.ToolAnnotations{
	//                              readOnly destructive idempotent openWorld
	"share":          mcpHints(false, false, false, true),
	"add":            mcpHints(false, true, false, true),
	"list":           mcpHints(true, false, true, false),
	"unshare":        mcpHints(false, true, true, true),
	"status":         mcpHints(true, false, true, false),
	"url":            mcpHints(true, false, true, false),
	"tags_list":      mcpHints(true, false, true, false),
	"tags_set":       mcpHints(false, true, true, true),
	"access_explain": mcpHints(true, false, true, false),
	"doctor":         mcpHints(true, false, true, true),
	"logs":           mcpHints(true, false, true, false),
	"invite_user":    mcpHints(false, false, false, true),
	"invite_device":  mcpHints(false, false, false, true),
	"invite_list":    mcpHints(true, false, true, true),
	"invite_revoke":  mcpHints(false, true, true, true),
	"invite_resend":  mcpHints(false, false, false, true),
	"template_list":  mcpHints(true, false, true, false),
	"template_plan":  mcpHints(true, false, true, false),
	"template_apply": mcpHints(false, false, true, true),
}

var mcpToolDefinitions = []mcpToolDefinition{
	{
		Name:        "share",
		Description: "Setting funnel true on this tool publishes the target to the entire public internet, so ask the user before doing that; with funnel false (the default) it exposes a local directory, one file, or an HTTP port only on the user's private Tailscale network. A directory target serves every file under it and is browsable; a regular-file target serves only that file and answers 404 for its siblings. New gateway apps admit the owner/admins and explicit grants; existing installations retain their mode. Human allow recipients use membership verification and necessary device invitations; incomplete setup returns an error with saved progress. A recipient allowed here has no expiry unless for or until limits it (people_add defaults to 24h); a binding that expires gets a 24h default, never a permanent grant. Use this after creating a local page or report that the user wants to open on another tailnet device. If status is needs_login, open auth_url in a browser and retry after authorization." + mcpPublicOwnerNote,
		InputSchema: objectSchema(map[string]any{
			"request_limits":    mcpRequestLimitsInputSchema,
			"no_daemon_install": map[string]any{"type": "boolean", "description": "Require an already running TSLink service; do not automatically install its background service."},
			"target":            map[string]any{"type": "string", "minLength": 1, "description": "Existing file or directory path, bare port from 1 to 65535, or host:port HTTP target. A file path shares that one file; a directory path shares everything under it. The daemon will proxy to any address it can reach on its own network; link-local and cloud-metadata addresses are refused only as literal IP addresses (unspecified addresses too) or the metadata.google.internal hostname: hostnames are not resolved and nothing is checked at connect time, so a name that resolves to one of those addresses is accepted."},
			"name":              map[string]any{"type": "string", "pattern": `^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`, "maxLength": 63, "description": "Optional requested DNS-label service name. A matching target is reused only if it already has this name; unrelated name collisions receive a numeric suffix."},
			"preserve_host":     map[string]any{"type": "boolean", "default": false, "description": "Proxy only: forward this node's trusted canonical external name in Host and X-Forwarded-Host; fail closed if unavailable. Default false keeps upstream Host rewriting."},
			"ephemeral":         map[string]any{"type": "boolean", "default": true, "description": "Keep true for temporary shares; set false only when the user wants durable tailnet node state."},
			"allow":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Principals allowed to reach the share over HTTP: email addresses, or tag:<name> ACL tags. Omitting it leaves the share readable by every member of the user's tailnet. Rejected together with funnel."},
			"tags":              map[string]any{"type": "array", "items": map[string]any{"type": "string", "pattern": `^tag:`}, "description": "ACL tags applied to the tailnet node, each prefixed tag:. Defaults to the configured default tag."},
			"funnel":            map[string]any{"type": "boolean", "default": false, "description": "Publish to the public internet through Tailscale Funnel. Requires public_ack true, an HTTP port target, and no allow entries."},
			"public_ack":        map[string]any{"type": "boolean", "default": false, "description": "Explicit acknowledgement that funnel exposes the target publicly. funnel true without it is rejected."},
			"funnel_ttl":        lifetimeSchema(true),
		}, "target"),
		OutputSchema: mcpShareOutputSchema,
	},
	{
		Name:        "add",
		Description: "Setting funnel true on this tool publishes the service to the entire public internet, so ask the user before doing that; otherwise it writes a registry entry for a proxy, file, or TCP service reachable on the user's private Tailscale network. New gateway apps admit the owner/admins and explicit grants; existing installations retain their mode. Human allow recipients use membership verification and necessary device invitations; incomplete setup returns an error with saved progress. A recipient allowed here has no expiry unless for or until limits it (people_add defaults to 24h); a binding that expires gets a 24h default, never a permanent grant. Use this instead of share when the user wants a named, configured service rather than a one-shot share; it installs the background service when absent unless no_daemon_install is true. Installation announcements go to stderr. After setup it returns current URL/enrollment evidence without an additional URL wait; use url to poll pending endpoints." + mcpPublicOwnerNote,
		InputSchema: objectSchema(map[string]any{
			"portal_only":       map[string]any{"type": "boolean", "description": "Create no app node; assign a route on the enabled gateway. App becomes people-scoped."},
			"remote":            map[string]any{"type": "string", "description": "HTTPS MagicDNS upstream in the gateway tailnet. Replaces target for type proxy and implies portal_only; requires an observed tagged gateway."},
			"portal_port":       map[string]any{"type": "integer", "minimum": 1, "maximum": 65535, "description": "Stable port for portal_only or remote."},
			"health":            healthInputSchema(),
			"request_limits":    mcpRequestLimitsInputSchema,
			"name":              map[string]any{"type": "string", "pattern": `^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`, "maxLength": 63, "description": "Registry service name (DNS label). An existing entry with this name is replaced."},
			"type":              map[string]any{"type": "string", "enum": serviceTypeValues(), "description": "proxy forwards HTTP to target; file serves the directory dir; tcp forwards a raw stream to target."},
			"target":            map[string]any{"type": "string", "description": "host:port or URL for proxy, host:port for tcp. Rejected for file. The daemon will proxy to any address it can reach on its own network; link-local and cloud-metadata addresses are refused only as literal IP addresses (unspecified addresses too) or the metadata.google.internal hostname: hostnames are not resolved and nothing is checked at connect time, so a name that resolves to one of those addresses is accepted."},
			"dir":               map[string]any{"type": "string", "description": "Absolute directory path for file. Rejected for proxy and tcp."},
			"allow":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Principals allowed to reach the service over HTTP: email addresses, or tag:<name> ACL tags. Omitting it leaves an HTTP service readable by every member of the user's tailnet. Unsupported for tcp and rejected together with funnel."},
			"tags":              map[string]any{"type": "array", "items": map[string]any{"type": "string", "pattern": `^tag:`}, "description": "ACL tags applied to the tailnet node, each prefixed tag:. Defaults to the configured default tag."},
			"requestable":       map[string]any{"type": "boolean", "default": false, "description": "Disclose this private HTTP/file app in the portal request form; default off."},
			"preserve_host":     map[string]any{"type": "boolean", "default": false, "description": "Proxy only: forward this node's trusted canonical external name in Host and X-Forwarded-Host; fail closed if unavailable. Default false keeps upstream Host rewriting."},
			"ephemeral":         map[string]any{"type": "boolean", "default": false, "description": "Register an ephemeral tailnet node that disappears on disconnect."},
			"funnel":            map[string]any{"type": "boolean", "default": false, "description": "Publish to the public internet through Tailscale Funnel. Requires type proxy, public_ack true, no allow entries, and no control_url."},
			"public_ack":        map[string]any{"type": "boolean", "default": false, "description": "Explicit acknowledgement that funnel exposes the service publicly. funnel true without it is rejected."},
			"funnel_ttl":        lifetimeSchema(true),
			"no_daemon_install": map[string]any{"type": "boolean", "description": "Save configuration without installing the background service."},
			"no_auto_provision": map[string]any{"type": "boolean", "default": false, "description": "Disable automatic Funnel policy provisioning. Only valid with funnel true."},
			"control_url":       map[string]any{"type": "string", "description": "Per-service custom control server URL, for example a Headscale deployment. A custom control server never receives the stored Tailscale credential or an auth key minted with it: while a credential is stored the daemon does not start such a service (credential_control_url_mismatch), and without one the node enrolls interactively on that server. Rejected together with funnel."},
		}, "name", "type"),
		OutputSchema: mcpAddOutputSchema,
	},
	{
		Name:         "list",
		Description:  "List locally registered TSLink services with exact runtime URLs and explicit Funnel requested/active/reason state. Use this to discover current shares or check whether public exposure actually activated.",
		InputSchema:  objectSchema(map[string]any{}),
		OutputSchema: mcpListOutputSchema,
	},
	{
		Name:        "unshare",
		Description: "Deletes a service and its tailnet device, so confirm with the user before calling this. It removes the named service from the local TSLink registry, deletes the service's tailnet device through the Tailscale API when TSLink holds its exact recorded NodeID (a device matched only by hostname is kept and reported), and deletes the service's local node state once no tailnet node of it survives; a running daemon finishes that last step itself. It is idempotent: a service already absent is success with removed false. Use this when the user asks to stop sharing a specific service." + mcpPublicOwnerNote,
		InputSchema: objectSchema(map[string]any{
			"name": map[string]any{"type": "string", "pattern": `^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`, "maxLength": 63, "description": "Exact registered service name to remove."},
		}, "name"),
		OutputSchema: mcpUnshareOutputSchema,
	},
	{
		Name:         "status",
		Description:  "Report local TSLink daemon, stored-credential, node-authorization, and service-count state. Use this before retrying a share or when diagnosing why a URL is not ready; a pending needs_login handoff includes auth_url even if the daemon stopped.",
		InputSchema:  objectSchema(map[string]any{}),
		OutputSchema: mcpStatusOutputSchema,
	},
	{
		Name:        "url",
		Description: "Return one registered service's exact runtime URL. Use this after add, or after a needs_login share was authorized; it reads local runtime evidence only and never guesses a hostname. It fails with url_not_ready until the daemon has published an exact URL, so pass wait to poll.",
		InputSchema: objectSchema(map[string]any{
			"name": map[string]any{"type": "string", "pattern": `^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`, "maxLength": 63, "description": "Exact registered service name."},
			"wait": map[string]any{"type": "string", "description": "Duration such as 30s to poll for an exact URL, at most 5m: Go syntax, where d is also accepted for days. Omitted or 0s returns immediately."},
		}, "name"),
		OutputSchema: mcpURLOutputSchema,
	},
	{
		Name:         "tags_list",
		Description:  "List every registered service with the ACL tags recorded for it locally. Use this before tags_set to see what a service currently carries; it reads the local registry and does not contact the tailnet.",
		InputSchema:  objectSchema(map[string]any{}),
		OutputSchema: mcpTagsListOutputSchema,
	},
	{
		Name:        "tags_set",
		Description: "Replace one service's ACL tags with a single tag in the local registry. This discards the service's other tags and can change who the tailnet policy lets reach it once the daemon restarts; it makes no remote ACL change." + mcpPublicOwnerNote,
		InputSchema: objectSchema(map[string]any{
			"service": map[string]any{"type": "string", "pattern": `^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`, "maxLength": 63, "description": "Exact registered service name."},
			"tag":     map[string]any{"type": "string", "pattern": `^tag:`, "description": "Single ACL tag, prefixed tag:. It replaces every tag currently on the service."},
		}, "service", "tag"),
		OutputSchema: mcpTagsSetOutputSchema,
	},
	{
		Name:        "access_explain",
		Description: "Explain what TSLink knows locally about one service's access: its exposure, whether an allow-list is enforced, and which layers this answer does not cover. Use this to answer \"who can reach this?\" honestly; it reads the local registry and proves nothing about live tailnet policy or backend authentication.",
		InputSchema: objectSchema(map[string]any{
			"service": map[string]any{"type": "string", "pattern": `^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`, "maxLength": 63, "description": "Exact registered service name."},
			"caller":  map[string]any{"type": "string", "description": "What-if caller tag:<name> or node:<StableID>; needs method and path."},
			"method":  map[string]any{"type": "string", "description": "What-if HTTP method."},
			"path":    map[string]any{"type": "string", "description": "What-if escaped request path."},
			"upgrade": map[string]any{"type": "boolean", "description": "What-if connection upgrade."},
		}, "service"),
		OutputSchema: mcpAccessExplainOutputSchema,
	},
	{
		Name:        "doctor",
		Description: "Run local TSLink diagnostics and return findings by severity. Use this when a share or URL is not working and status was not enough; it inspects local config, registry, credentials metadata and runtime state, writes nothing, and reports health_exit_code instead of failing. A reduced MCP role gets only the status reader's daemon state and health findings for its apps, with withheld naming the omitted fields.",
		InputSchema: objectSchema(map[string]any{
			"probe_external": map[string]any{"type": "boolean", "default": false, "description": "Also attempt a short TCP connection to non-loopback service targets. Leave false unless the user asked to test reachability of a remote backend."},
		}),
		OutputSchema: mcpDoctorOutputSchema,
	},
	{
		Name:        "logs",
		Description: "Read recent lines from the local TSLink daemon log. Use this when status and doctor did not explain a failure and the daemon's own account of what happened is needed; it opens the local log file read-only, returns a recent window rather than the whole file, and redacts credential material, Tailscale login and invitation URLs, and email addresses before returning anything.",
		InputSchema: objectSchema(map[string]any{
			"source": map[string]any{"type": "string", "enum": []string{"err", "out"}, "default": "err", "description": "err is the structured application log and is almost always the one wanted; out is the daemon's stdout."},
			"last":   map[string]any{"type": "integer", "minimum": 1, "maximum": mcpLogsMaxLast, "default": mcpLogsDefaultLast, "description": "Maximum number of lines to return, counted from the newest."},
			"level":  map[string]any{"type": "string", "enum": []string{"debug", "info", "warn", "error"}, "description": "Minimum producer log level. Omitting it returns every level."},
			"since":  map[string]any{"type": "string", "description": "Duration such as 15m, 6h or 2d bounding how far back to read (Go syntax, plus d for days); defaults to 1h and may not exceed 7d (168h). Widen it only after the default window came back empty."},
		}),
		OutputSchema: mcpLogsOutputSchema,
	},
	{
		Name:        "invite_user",
		Description: "Sends a real Tailscale invitation to a real email address, so confirm the address and role with the user before calling this. The invitation joins the recipient to the user's tailnet. Set print_link true to receive a bearer invite URL instead of having Tailscale send the email. A role other than member is refused with mcp_elevated_invite_refused unless the owner set mcp.allow_elevated_invites in config.json; the user can always run tslink invite user themselves.",
		InputSchema: objectSchema(map[string]any{
			"email":      map[string]any{"type": "string", "description": "Recipient email address."},
			"role":       map[string]any{"type": "string", "enum": tailapi.InviteRoles(), "description": "Role assigned on acceptance. Defaults to member. Any other role needs the owner's opt-in (mcp.allow_elevated_invites in config.json)."},
			"print_link": map[string]any{"type": "boolean", "default": false, "description": "Do not send email; return the API-provided invite URL for the user to deliver. Anyone holding that URL can accept."},
		}, "email"),
		OutputSchema: mcpInviteCreateOutputSchema,
	},
	{
		Name:        "invite_device",
		Description: "Sends a real device-sharing invitation to a real email address outside the tailnet, so confirm the service and address with the user before calling this. It shares one TSLink-owned service device with that person. For an HTTP or file service it also saves their access: a grant this call creates has no expiry (use people_add with for/until to limit it), a grant they already have keeps its deadline, and a binding that expires cannot create a permanent grant, so it gets 24h or a refusal. Set print_link true to receive a bearer invite URL instead of having Tailscale send the email.",
		InputSchema: objectSchema(map[string]any{
			"service":         map[string]any{"type": "string", "pattern": `^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`, "maxLength": 63, "description": "Exact registered service name whose device is shared."},
			"email":           map[string]any{"type": "string", "description": "Recipient email address."},
			"print_link":      map[string]any{"type": "boolean", "default": false, "description": "Do not send email; return the API-provided invite URL for the user to deliver. Anyone holding that URL can accept."},
			"multi_use":       map[string]any{"type": "boolean", "default": false, "description": "Allow the invitation to be accepted more than once."},
			"allow_exit_node": map[string]any{"type": "boolean", "default": false, "description": "Allow the recipient to route traffic through the shared device as an exit node. Needs the owner's opt-in (mcp.allow_elevated_invites in config.json); otherwise refused with mcp_elevated_invite_refused."},
		}, "service", "email"),
		OutputSchema: mcpInviteCreateOutputSchema,
	},
	{
		Name:        "invite_list",
		Description: "List open tailnet user invitations and TSLink-owned device invitations. Use this before invite_revoke or invite_resend to find an invite id; it reads the Tailscale API and sends nothing. complete false means at least one device could not be checked.",
		InputSchema: objectSchema(map[string]any{
			"show_urls": map[string]any{"type": "boolean", "default": false, "description": "Include bearer invite URLs. They are redacted by default because anyone holding one can accept the invitation."},
		}),
		OutputSchema: mcpInviteListOutputSchema,
	},
	{
		Name:        "invite_revoke",
		Description: "Cancels a real outstanding invitation on the user's tailnet, so confirm with the user before calling this. A revoked invitation can no longer be accepted and cannot be un-revoked; issue a new one instead. Use invite_list to find the id.",
		InputSchema: objectSchema(map[string]any{
			"kind":      map[string]any{"type": "string", "enum": []string{tailapi.InviteKindUser, tailapi.InviteKindDevice}, "description": "Invite namespace the id belongs to."},
			"invite_id": map[string]any{"type": "string", "description": "Invite id from invite_list."},
		}, "kind", "invite_id"),
		OutputSchema: mcpInviteRevokeOutputSchema,
	},
	{
		Name:        "invite_resend",
		Description: "Sends another real invitation email to the original recipient, so confirm with the user before calling this. It only works for an invitation Tailscale emailed; a print_link invitation has no recipient to email. Use invite_list to find the id.",
		InputSchema: objectSchema(map[string]any{
			"kind":      map[string]any{"type": "string", "enum": []string{tailapi.InviteKindUser, tailapi.InviteKindDevice}, "description": "Invite namespace the id belongs to."},
			"invite_id": map[string]any{"type": "string", "description": "Invite id from invite_list."},
		}, "kind", "invite_id"),
		OutputSchema: mcpInviteResendOutputSchema,
	},
	{
		Name:         "template_list",
		Description:  "Return built-in multi-service template names, summaries and service counts. Use template_list to choose a fixed private stack before template_plan; recipe_list offers app-specific recipes and configuration advice instead. Reads the built-in catalog only, without registry writes; templates never install or start third-party applications.",
		InputSchema:  objectSchema(map[string]any{}),
		OutputSchema: mcpTemplateListOutputSchema,
	},
	{
		Name:        "template_plan",
		Description: "Preview a fixed built-in multi-service stack against the local registry; return each service configuration and create-or-skip action, with created/skipped counts. Use template_plan before template_apply to review without registry writes; recipe_plan previews one app-specific recipe with overrides instead.",
		InputSchema: objectSchema(map[string]any{
			"name": map[string]any{"type": "string", "description": "Template name from template_list."},
		}, "name"),
		OutputSchema: mcpTemplatePlanOutputSchema,
	},
	{
		Name:        "template_apply",
		Description: "Write a fixed built-in multi-service stack's missing services into the local registry; return per-service created-or-skipped actions and counts. Use template_apply after reviewing template_plan; recipe_apply registers one app-specific recipe with overrides instead. Existing names stay untouched. Installs the background service when absent unless no_daemon_install is true; never installs or starts third-party applications.",
		InputSchema: objectSchema(map[string]any{
			"no_daemon_install": map[string]any{"type": "boolean", "description": "Save configuration without installing the background service."},
			"name":              map[string]any{"type": "string", "description": "Template name from template_list."},
		}, "name"),
		OutputSchema: mcpTemplateApplyOutputSchema,
	},
}

// mcpActions is the seam between the JSON-RPC layer and the command
// implementations. Every field forwards to the same internal function the
// matching CLI command calls. Reduced single-app mutations call the shared
// registry operations; their refusals also stay in the domain layer.
type mcpActions struct {
	portalRouteChange func(context.Context, portalRouteArguments, bool) (any, error)
	portalRouteList   func() (any, error)
	extend            func(context.Context, extendArguments) (any, error)
	accessLog         func(accessLogArguments) (accesslog.Result, error)
	accessSummary     func(accessLogArguments) (accesslog.Summary, error)
	portalChange      func(context.Context, portalArguments, bool) (any, error)
	session           *mcpscope.Session
	nowFn             func() time.Time
	audit             func(context.Context, mcpaudit.Entry) error
	auditRead         func() ([]mcpaudit.Entry, error)
	registryPath      string
	personApp         func(context.Context, string, string, string, bool, bool) (any, error)
	appRestart        func(context.Context, string) (any, error)
	healthSet         func(context.Context, healthSetArguments) (any, error)
	limitsSet         func(context.Context, limitsSetArguments) (any, error)
	callersList       func(callersListArguments) (any, error)
	callersSet        func(context.Context, callersSetArguments) (any, error)
	callersClear      func(context.Context, string) (any, error)
	blocksList        func(blocksListArguments) (any, error)
	isolate           func(context.Context, isolateArguments) (any, error)
	freeze            func(context.Context, freezeArguments) (any, error)
	unblock           func(context.Context, unblockArguments) (any, error)
	guest             func(context.Context, string, guestArguments) (any, error)
	peopleChange      func(context.Context, peopleArguments, bool) (any, error)
	peopleList        func() (any, error)
	peopleRemove      func(context.Context, string, map[string]string) (any, error)
	share             func(context.Context, shareRequest) (ShareResult, error)
	add               func(context.Context, AddParams, bool) (any, error)
	list              func(context.Context) (any, error)
	unshare           func(context.Context, string) (any, error)
	status            func(context.Context) (any, error)
	url               func(context.Context, string, time.Duration) (any, error)
	tagsList          func() (any, error)
	tagsSet           func(context.Context, string, string) (any, error)
	accessExplain     func(accessExplainArguments) (any, error)
	doctor            func(context.Context, bool) (any, error)
	logs              func(mcpLogsArguments) (any, error)
	inviteUser        func(context.Context, string, string, bool) (any, error)
	inviteDevice      func(context.Context, mcpInviteDeviceArguments) (any, error)
	inviteList        func(context.Context, bool) (any, error)
	inviteRevoke      func(context.Context, string, string) (any, error)
	inviteResend      func(context.Context, string, string) (any, error)
	appsDetect        func(context.Context) (any, error)
	recipeList        func() (any, error)
	recipeApply       func(context.Context, recipeRequest, bool) (any, error)
	templateList      func() (any, error)
	templatePlan      func(string) (any, error)
	templateApply     func(context.Context, string, bool) (any, error)
	requestsList      func(context.Context) (any, error)
	requestEvents     func() ([]registry.RequestEvent, error)
	requestsDecide    func(context.Context, requestDecisionArguments, bool) (any, error)
	portalCheck       func(context.Context) error
}

// mcpAddArguments is the wire shape of the add tool's arguments.
type mcpAddArguments struct {
	For             *string                 `json:"for,omitempty"`
	Until           *string                 `json:"until,omitempty"`
	AckNever        bool                    `json:"ack_never,omitempty"`
	PrintLinks      bool                    `json:"print_links,omitempty"`
	PortalOnly      bool                    `json:"portal_only,omitempty"`
	Remote          string                  `json:"remote,omitempty"`
	PortalPort      int                     `json:"portal_port,omitempty"`
	RequestLimits   *registry.RequestLimits `json:"request_limits,omitempty"`
	Health          *registry.HealthConfig  `json:"health,omitempty"`
	Name            string                  `json:"name"`
	Type            string                  `json:"type"`
	Target          string                  `json:"target,omitempty"`
	Dir             string                  `json:"dir,omitempty"`
	Allow           []string                `json:"allow,omitempty"`
	Tags            []string                `json:"tags,omitempty"`
	PreserveHost    bool                    `json:"preserve_host,omitempty"`
	Requestable     bool                    `json:"requestable,omitempty"`
	Ephemeral       bool                    `json:"ephemeral,omitempty"`
	Funnel          bool                    `json:"funnel,omitempty"`
	PublicAck       bool                    `json:"public_ack,omitempty"`
	FunnelTTL       *string                 `json:"funnel_ttl,omitempty"`
	NoAutoProvision bool                    `json:"no_auto_provision,omitempty"`
	NoDaemonInstall bool                    `json:"no_daemon_install,omitempty"`
	ControlURL      string                  `json:"control_url,omitempty"`
}

// mcpInviteDeviceArguments is the wire shape of the invite_device arguments.
type mcpInviteDeviceArguments struct {
	Service       string `json:"service"`
	Email         string `json:"email"`
	PrintLink     bool   `json:"print_link,omitempty"`
	MultiUse      bool   `json:"multi_use,omitempty"`
	AllowExitNode bool   `json:"allow_exit_node,omitempty"`
}

// addParamsFromMCPArguments maps the tool's type/target/dir triple onto the
// AddParams shape `tslink add` builds from --proxy/--dir/--tcp. It is pure
// argument translation: every admission rule stays in buildService and
// registry.ValidateService, which both surfaces then run identically. The
// second return value is buildService's PreserveFunnelExpiry input: an absent
// funnel_ttl preserves an existing entry's deadline, exactly as an unset
// --funnel-ttl does.
func addParamsFromMCPArguments(args mcpAddArguments) (AddParams, bool, error) {
	params := AddParams{
		For: args.For, Until: args.Until, AckNever: args.AckNever, PrintLinks: args.PrintLinks,
		ExplicitFields: map[string]bool{"tags": args.Tags != nil, "funnel": args.Funnel, "ephemeral": args.Ephemeral, "control_url": args.ControlURL != ""},
		PortalOnly:     args.PortalOnly, PortalPort: args.PortalPort, Remote: args.Remote,
		Health:          args.Health,
		RequestLimits:   args.RequestLimits,
		Name:            args.Name,
		Ephemeral:       args.Ephemeral,
		PreserveHost:    args.PreserveHost,
		Requestable:     args.Requestable,
		Tags:            strings.Join(args.Tags, ","),
		Allow:           strings.Join(args.Allow, ","),
		Funnel:          args.Funnel,
		Public:          args.PublicAck,
		NoAutoProvision: args.NoAutoProvision,
		NoDaemonInstall: args.NoDaemonInstall,
		ControlURL:      args.ControlURL,
	}
	if args.FunnelTTL != nil {
		params.FunnelTTL = *args.FunnelTTL
		params.FunnelTTLSet = true
	}
	if args.Remote != "" && (args.Type != registry.TypeProxy || args.Target != "") {
		return AddParams{}, false, output.ErrUsage("remote requires type proxy and replaces target")
	}
	switch args.Type {
	case registry.TypeProxy:
		if args.Target == "" && args.Remote == "" {
			return AddParams{}, false, output.ErrUsage("target is required for proxy type")
		}
		if args.Dir != "" {
			return AddParams{}, false, output.ErrUsage("dir is not supported for proxy type")
		}
		params.Proxy = args.Target
	case registry.TypeFile:
		if args.Dir == "" {
			return AddParams{}, false, output.ErrUsage("dir is required for file type")
		}
		if args.Target != "" {
			return AddParams{}, false, output.ErrUsage("target is not supported for file type")
		}
		params.Dir = args.Dir
	case registry.TypeTCP:
		if args.Target == "" {
			return AddParams{}, false, output.ErrUsage("target is required for tcp type")
		}
		if args.Dir != "" {
			return AddParams{}, false, output.ErrUsage("dir is not supported for tcp type")
		}
		params.TCP = args.Target
	default:
		return AddParams{}, false, registry.ServiceTypeAmbiguousError()
	}
	return params, args.FunnelTTL == nil, nil
}

// durationDay is the length of the d unit parseDuration adds to Go's syntax.
const durationDay = 24 * time.Hour

// parseDuration is the operational duration grammar for what an agent or a person
// types: Go's time.ParseDuration syntax (300ms, 1.5h, 2h45m) plus d for days
// of 24 hours (7d, 1d12h, 1.5d); surrounding space is ignored. The MCP logs
// since, the url wait, login --expires-in and the event
// stream's events_keepalive read it, each within its own bounds. Every
// duration TSLink prints, such as funnel_remaining, is Go's
// time.Duration.String form (167h59m59s, 0s), which it reads back.
func parseDuration(value string) (time.Duration, error) {
	return duration.Parse(value)
}

// parseMCPWait reads the url tool's optional duration (Go syntax or days). It mirrors
// `tslink url --wait`, where a non-positive duration means "do not poll",
// except that it is capped at mcpMaxURLWait: a stdio server has no other way
// to bound how long one call keeps it alive.
func parseMCPWait(raw string) (time.Duration, error) {
	if raw == "" {
		return 0, nil
	}
	wait, err := parseDuration(raw)
	if err != nil {
		return 0, output.ErrUsage(fmt.Sprintf("invalid wait duration %q: %v", raw, err))
	}
	if wait > mcpMaxURLWait {
		return 0, output.ErrUsage(fmt.Sprintf("wait %q exceeds the maximum of %s", raw, mcpMaxURLWait))
	}
	return wait, nil
}

type mcpServiceSummary = ListServiceSummary

type mcpStatusSummary struct {
	Portal                 *tsRuntime.PortalState `json:"portal,omitempty"`
	AccessLog              accesslog.Health       `json:"access_log"`
	MCPBindings            []mcpBindingView       `json:"mcp_bindings,omitempty"`
	Services               []mcpHealthService     `json:"services"`
	Credentials            StatusCredentials      `json:"credentials"`
	Alerts                 health.AlertsView      `json:"alerts"`
	Supervision            Supervision            `json:"supervision"`
	Authenticated          bool                   `json:"authenticated"`
	CredentialStored       bool                   `json:"credential_stored"`
	NodeAuthorized         bool                   `json:"node_authorized"`
	AuthorizedServiceCount int                    `json:"authorized_service_count"`
	DaemonRunning          bool                   `json:"daemon_running"`
	DaemonState            string                 `json:"daemon_state"`
	ServiceCount           int                    `json:"service_count"`
	Status                 string                 `json:"status,omitempty"`
	AuthURL                string                 `json:"auth_url,omitempty"`
	Next                   []string               `json:"next,omitempty"`
	GuestLinks             []registry.GuestView   `json:"guest_links"`
}

// mcpStatusFn reads what the status tool reports. Like every read-only tool it
// reads readOnlyStatus, which records nothing. Tests replace it.
var mcpStatusFn = readOnlyStatus.getPollableStatus

func defaultMCPActions(paths sharePaths, errOut io.Writer) mcpActions {
	durationClock := durationNowFn
	peopleClock := peopleNowFn
	journal := mcpaudit.Journal{Path: mcpAuditPath(paths.Registry)}
	nowFn := time.Now
	return mcpActions{
		guest: func(ctx context.Context, name string, a guestArguments) (any, error) {
			switch name {
			case "guest_create":
				return createGuestContext(ctx, paths, a, durationClock())
			case "guest_list":
				list, e := registry.ListGuests(paths.Registry, durationClock())
				return map[string]any{"grants": list}, e
			case "guest_show":
				view, e := registry.ShowGuest(paths.Registry, a.ID, durationClock())
				return map[string]any{"grant": view}, e
			case "guest_revoke":
				view, e := registry.RevokeGuestContext(ctx, paths.Registry, a.ID, durationClock())
				return map[string]any{"grant": view}, e
			}
			return nil, output.ErrUsage("unknown guest action")
		},
		accessLog: func(a accessLogArguments) (accesslog.Result, error) {
			return readAccessLogAt(filepath.Dir(paths.Registry), a)
		},
		accessSummary: func(a accessLogArguments) (accesslog.Summary, error) {
			r, e := readAccessLogAt(filepath.Dir(paths.Registry), a)
			return r.Summary, e
		},
		registryPath: paths.Registry,
		audit:        journal.Record, auditRead: journal.Read, nowFn: nowFn,
		personApp: func(ctx context.Context, who, app, lifetime string, revoke, ackNever bool) (any, error) {
			if !revoke {
				result, err := grantAccess(ctx, paths, grantAccessIntent{Arguments: peopleArguments{Who: who, Apps: []string{app}, For: &lifetime, AckNever: ackNever, Now: nowFn()}, PreserveRevoked: true, Tool: "people_grant"})
				if err != nil {
					return result, err
				}
				return map[string]any{"person": result.Person, "app": app, "revoked": false, "access": result.Access, "complete": result.Complete, "invites": result.Invites, "message": result.Message}, nil
			}
			session, _ := mcpscope.FromContext(ctx)
			p, err := registry.ChangePersonAppAuthorized(paths.Registry, session, who, app, lifetime, revoke, nowFn, peopleMutationAuthorization(ctx), ctx)
			if err != nil {
				return nil, err
			}
			return map[string]any{"person": peopleView(p, peopleURLs(paths), nowFn()), "app": app, "revoked": revoke}, nil
		},
		healthSet: func(ctx context.Context, args healthSetArguments) (any, error) {
			return setHealthContext(ctx, paths.Registry, args)
		},
		limitsSet: func(ctx context.Context, args limitsSetArguments) (any, error) {
			return setLimitsContext(ctx, paths.Registry, args)
		},
		callersList: func(args callersListArguments) (any, error) {
			return listCallers(paths.Registry, args)
		},
		callersSet: func(ctx context.Context, args callersSetArguments) (any, error) {
			return setCallersContext(ctx, paths.Registry, args)
		},
		callersClear: func(ctx context.Context, app string) (any, error) {
			return clearCallersContext(ctx, paths.Registry, app)
		},
		blocksList: func(args blocksListArguments) (any, error) {
			return listBlocks(paths.Registry, args)
		},
		isolate: func(ctx context.Context, args isolateArguments) (any, error) {
			return isolateContext(ctx, paths.Registry, args)
		},
		freeze: func(ctx context.Context, args freezeArguments) (any, error) {
			return freezeContext(ctx, paths.Registry, args)
		},
		unblock: func(ctx context.Context, args unblockArguments) (any, error) {
			return unblockContext(ctx, paths.Registry, args)
		},
		appRestart: func(ctx context.Context, app string) (any, error) {
			session, _ := mcpscope.FromContext(ctx)
			generation, err := registry.RequestAppRestart(paths.Registry, session, app, nowFn, ctx)
			return map[string]any{"app": app, "restart_generation": generation, "queued": err == nil}, err
		},
		requestEvents: func() ([]registry.RequestEvent, error) {
			r, err := registry.ListAccessRequests(paths.Registry, peopleClock())
			if err != nil {
				return nil, err
			}
			events := make([]registry.RequestEvent, 0, len(r))
			for _, item := range r {
				events = append(events, item.Event())
			}
			return events, nil
		},
		requestsList: func(ctx context.Context) (any, error) {
			if err := requireRequestOwner(ctx, paths.Registry); err != nil {
				return nil, err
			}
			return listRequestsContext(ctx, paths.Registry, peopleClock())
		},
		requestsDecide: func(ctx context.Context, args requestDecisionArguments, approve bool) (any, error) {
			if err := requireRequestOwner(ctx, paths.Registry); err != nil {
				return nil, err
			}
			return decideRequestContext(ctx, paths.Registry, args, approve, peopleClock())
		},
		extend: func(ctx context.Context, args extendArguments) (any, error) {
			return extendLifetimeContext(ctx, paths.Registry, args, durationClock())
		},
		portalCheck: func(ctx context.Context) error { return requireRequestOwner(ctx, paths.Registry) },
		portalRouteChange: func(ctx context.Context, args portalRouteArguments, remove bool) (any, error) {
			return changePortalRoute(ctx, paths, args, remove)
		},
		portalRouteList: func() (any, error) { return portalRoutes(paths) },
		portalChange: func(ctx context.Context, args portalArguments, enable bool) (any, error) {
			return changePortalContext(ctx, paths, args, enable)
		},
		peopleChange: func(ctx context.Context, args peopleArguments, update bool) (any, error) {
			args.Now = peopleClock()
			return changePeople(ctx, paths, args, update)
		},
		peopleList: func() (any, error) { return listPeople(paths) },
		peopleRemove: func(ctx context.Context, who string, reconcile map[string]string) (any, error) {
			return removePeopleContext(ctx, paths.Registry, who, reconcile)
		},
		share: func(ctx context.Context, req shareRequest) (ShareResult, error) {
			req.Now = durationClock()
			return executeShare(ctx, paths, req, defaultURLWait, errOut)
		},
		add: func(ctx context.Context, params AddParams, preserveFunnelExpiry bool) (any, error) {
			if params.Now.IsZero() {
				params.Now = durationClock()
			}
			svc, err := buildService(params)
			if err != nil {
				return nil, err
			}
			svc, err = resolveAddService(svc, params)
			if err != nil {
				return nil, err
			}
			result, _, err := executeAdd(addAccessContext(ctx, params), svc, paths.Registry, paths.PID, paths.Snapshot, preserveFunnelExpiry, 0, params.Now, func() error {
				return ensureDaemonFn(ctx, errOut, params.NoDaemonInstall)
			})
			if err != nil {
				return nil, err
			}
			return result, nil
		},
		list: func(ctx context.Context) (any, error) {
			result, err := readOnlyStatus.loadListResultForPaths(ctx, paths.Registry, paths.PID, paths.Snapshot, listOptions{})
			if err != nil {
				return nil, err
			}
			summaries, ok := result.Services.([]ListServiceSummary)
			if !ok {
				return nil, fmt.Errorf("unexpected list result type %T", result.Services)
			}
			services := make([]mcpServiceSummary, 0, len(summaries))
			for _, service := range summaries {
				services = append(services, mcpServiceSummary(service))
			}
			return map[string]any{"services": services}, nil
		},
		unshare: func(ctx context.Context, name string) (any, error) {
			return unshareMCPService(ctx, paths, name)
		},
		status: func(ctx context.Context) (any, error) {
			status, err := mcpStatusFn(ctx, paths.PID, paths.Registry, paths.Snapshot, paths.AuthHandoff)
			if err != nil {
				return nil, err
			}
			result := mcpStatusSummary{
				Portal:      &status.Portal,
				GuestLinks:  status.GuestLinks,
				AccessLog:   status.AccessLog,
				MCPBindings: status.MCPBindings,
				Credentials: status.Credentials, Alerts: status.Alerts, Services: mcpHealthServices(status.Services),
				Supervision:            status.Supervision,
				Authenticated:          status.Authenticated,
				CredentialStored:       status.CredentialStored,
				NodeAuthorized:         status.NodeAuthorized,
				AuthorizedServiceCount: status.AuthorizedServiceCount,
				DaemonRunning:          status.DaemonRunning,
				DaemonState:            status.DaemonState,
				ServiceCount:           status.ServiceCount,
				Next:                   append([]string(nil), status.Next...),
			}
			if status.AuthStatus == authStatusNeedsLogin && status.AuthURL != "" {
				result.Status = authStatusNeedsLogin
				result.AuthURL = status.AuthURL
			}
			return result, nil
		},
		url: func(ctx context.Context, name string, wait time.Duration) (any, error) {
			return readOnlyStatus.resolveServiceURL(ctx, paths.PID, paths.Registry, paths.Snapshot, name, wait)
		},
		tagsList: func() (any, error) {
			return tagsListResultForPath(paths.Registry)
		},
		tagsSet: func(ctx context.Context, service, tag string) (any, error) {
			result, err := tagsSetForPathContext(ctx, paths.Registry, service, tag)
			if err != nil {
				return nil, tagsServiceError(err)
			}
			return result, nil
		},
		accessExplain: func(args accessExplainArguments) (any, error) {
			return accessExplainForArguments(paths.Registry, args)
		},
		doctor: func(ctx context.Context, probeExternal bool) (any, error) {
			return buildDoctorResult(ctx, doctorOptions{
				ProbeExternal:       probeExternal,
				RegistryPath:        paths.Registry,
				PIDPath:             paths.PID,
				RuntimeSnapshotPath: paths.Snapshot,
				AuthHandoffPath:     paths.AuthHandoff,
				ReadOnly:            true,
			}), nil
		},
		logs: func(args mcpLogsArguments) (any, error) {
			logDir, err := logsLogDirFn()
			if err != nil {
				return nil, err
			}
			return collectMCPLogs(logDir, args)
		},
		inviteUser: func(ctx context.Context, email, role string, printLink bool) (any, error) {
			if role != "" && role != tailapi.InviteRoleMember && tailapi.ValidateInviteRole(role) == nil {
				if err := mcpRefuseElevatedInvite("a "+role+" invitation", fmt.Sprintf("tslink invite user %s --role %s", email, role)); err != nil {
					return nil, err
				}
			}
			invite, err := inviteUserCreate(ctx, email, role, printLink)
			if err != nil {
				return nil, err
			}
			return InviteMutationResult{Invite: invite, RemoteSideEffectPlan: invitePlan(invite, "create")}, nil
		},
		inviteDevice: func(ctx context.Context, args mcpInviteDeviceArguments) (any, error) {
			if args.AllowExitNode {
				if err := mcpRefuseElevatedInvite("a device invitation that allows exit-node use", fmt.Sprintf("tslink invite device %s %s --allow-exit-node", args.Service, args.Email)); err != nil {
					return nil, err
				}
			}
			invite, err := inviteDeviceCreate(ctx, paths.Registry, paths.PID, paths.Snapshot, args.Service, args.Email, args.PrintLink, args.MultiUse, args.AllowExitNode)
			if err != nil {
				return nil, err
			}
			return InviteMutationResult{Invite: invite, RemoteSideEffectPlan: invitePlan(invite, "create")}, nil
		},
		inviteList: func(ctx context.Context, showURLs bool) (any, error) {
			return inviteListCollect(ctx, paths.Registry, paths.PID, paths.Snapshot, showURLs)
		},
		inviteRevoke: func(ctx context.Context, kind, id string) (any, error) {
			return inviteRevokeExecute(ctx, staticInvitePaths(paths.Registry, paths.PID, paths.Snapshot), kind, id)
		},
		inviteResend: func(ctx context.Context, kind, id string) (any, error) {
			return inviteResendExecute(ctx, staticInvitePaths(paths.Registry, paths.PID, paths.Snapshot), kind, id)
		},
		appsDetect: func(ctx context.Context) (any, error) { return detectApps(ctx, paths.Registry) },
		recipeList: func() (any, error) { return recipes.List(), nil },
		recipeApply: func(ctx context.Context, req recipeRequest, dryRun bool) (any, error) {
			req.Now = durationClock()
			return applyRecipe(ctx, req, paths.Registry, dryRun, errOut)
		},
		templateList: func() (any, error) {
			return listTemplatesResult(), nil
		},
		templatePlan: func(name string) (any, error) {
			return applyTemplate(name, paths.Registry, true)
		},
		templateApply: func(ctx context.Context, name string, noInstall bool) (any, error) {
			result, err := applyTemplateContext(ctx, name, paths.Registry, false)
			if err != nil {
				return nil, err
			}
			if err := ensureDaemonFn(ctx, errOut, noInstall); err != nil {
				return nil, daemonRegistryRetainedError(err)
			}
			return result, nil
		},
	}
}

// unshareMCPService is the unshare tool: the CLI's idempotent remove, with
// the result `tslink remove --json` carries.
func unshareMCPService(ctx context.Context, paths sharePaths, name string) (any, error) {
	if err := registry.ValidateName(name); err != nil {
		return nil, err
	}
	removed, err := removeServiceResultContext(ctx, paths.Registry, paths.Ownership, name)
	if err != nil {
		return nil, err
	}
	return removed, nil
}

// --- Transport ------------------------------------------------------------
//
// Framing, session lifecycle and protocol-version negotiation belong to the
// official Go SDK (github.com/modelcontextprotocol/go-sdk). Everything above
// this line — the tool definitions, their schemas, and the mcpActions seam
// onto the CLI's own functions — is transport-independent and is handed to the
// SDK unchanged.

// mcpServerName is the server identity reported in initialize results.
const mcpServerName = "tslink"

// mcpInstructions is the session-level guidance handed to a connecting client.
// It names the tools whose descriptions carry a confirmation requirement, so a
// client that reads instructions before tool descriptions still gets the
// warning.
const mcpInstructions = "Use share to expose a local page to the private tailnet. A needs_login tool result is successful: open auth_url and retry after authorization. Confirm with the user before any tool whose description says it publishes publicly, deletes, or sends a real invitation: share/add with funnel true, unshare, people_add, people_update, people_remove, and invite_user, invite_device, invite_revoke, invite_resend."

// mcpServerVersion is the version reported in serverInfo. Unstamped
// development builds report "dev" rather than an empty string, which some
// clients render as a missing field.
func mcpServerVersion() string {
	if Version == "" {
		return "dev"
	}
	return Version
}

// newMCPServer builds the SDK server carrying the tool surface declared in
// mcpToolDefinitions.
//
// Tools are registered with [mcp.Server.AddTool], the low-level entry point,
// rather than the generic mcp.AddTool: the schemas in this file are
// hand-written to say things to a model that Go struct inference cannot
// express, and the generic path would replace them with reflected ones. The
// cost is that argument decoding and result construction stay this package's
// responsibility, which is what keeps them byte-identical to the pre-SDK
// server.
func newMCPServer(actions mcpActions) *mcp.Server {
	server := mcp.NewServer(
		&mcp.Implementation{Name: mcpServerName, Version: mcpServerVersion()},
		&mcp.ServerOptions{
			Instructions: mcpInstructions,
			// The tool set is fixed at build time, so listChanged would promise
			// a notification that never arrives, and there is no logging
			// feature here for a client to configure. Declaring capabilities
			// explicitly keeps the advertisement to what the server does.
			Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		},
	)
	for _, definition := range mcpToolDefinitions {
		if !mcpSession(actions).Scope.ToolAllowed(definition.Name) {
			continue
		}
		title := mcpToolTitles[definition.Name]
		annotations := &mcp.ToolAnnotations{}
		if hints := mcpToolHints[definition.Name]; hints != nil {
			*annotations = *hints
		}
		annotations.Title = title
		server.AddTool(&mcp.Tool{
			Name:         definition.Name,
			Title:        title,
			Description:  definition.Description,
			InputSchema:  definition.InputSchema,
			OutputSchema: mcpAdvertisedOutputSchema(definition, mcpSession(actions).Scope),
			Annotations:  annotations,
		}, mcpToolHandler(definition.Name, actions))
	}
	return server
}

// runMCPStdio serves one MCP session over newline-delimited JSON-RPC on in and
// out. It returns when the peer closes the stream, when ctx is cancelled, or
// when the transport fails.
//
// The SDK decodes input on a separate goroutine. Its Connection.Read EOF is
// the first reliable indication that all preceding values have been accepted
// by the dispatcher. At that point, finish response writes before asking the
// SDK to drain its remaining notification queue and close.
//
// Calls still running mcpEOFWatchdogDelay after end of input are cancelled and
// the session ends with errMCPEOFWatchdog. Once the session is cancelled, for
// that reason or because ctx was, it waits at most mcpCancelGrace for the
// handlers, so one that ignores cancellation cannot keep the process alive.
func runMCPStdio(ctx context.Context, in io.Reader, out io.Writer, actions mcpActions) error {
	if ctx == nil {
		// cobra leaves Command.Context nil until the command tree is executed,
		// and the SDK selects on Done.
		ctx = context.Background()
	}
	watchdogDelay, cancelGrace, writeGrace := mcpEOFWatchdogDelay, mcpCancelGrace, mcpWriteGrace
	sessionCtx, cancelSession := context.WithCancelCause(ctx)
	defer cancelSession(nil)
	reader := newMCPRecordLimitReader(in, mcpMaxRecordBytes)
	writer := newMCPNonClosingWriter(out)
	// On every return, including one that abandons a handler after
	// mcpCancelGrace, nothing writes to out afterwards and what was written
	// is complete, unless a write outlasted mcpWriteGrace.
	defer writer.release(writeGrace)
	server := newMCPServer(actions)
	settled := make(chan struct{})
	transport := &mcpDrainTransport{
		inner:      &mcp.IOTransport{Reader: reader, Writer: writer},
		reader:     reader,
		caller:     sessionCtx,
		decodedEOF: make(chan struct{}),
	}
	session, err := server.Connect(ctx, transport, nil)
	if err != nil {
		return err
	}
	go func() {
		select {
		case <-sessionCtx.Done():
			// The SDK's graceful session Close can leave a context-aware tool
			// running. Closing the actual connection first makes readIncoming
			// cancel requests, including a tool that outlives stdin.
			_ = transport.connection.Close()
			_ = session.Close()
		case <-settled:
		}
	}()
	go func() {
		select {
		case <-transport.decodedEOF:
			// Do not set connClosing while a call still needs its response:
			// pinned SDK rejects writes after Close starts. The wrapper has
			// observed every decoded call and response at this EOF boundary.
			watchdog := time.AfterFunc(watchdogDelay, func() {
				cancelSession(fmt.Errorf("%w: still running %s after stdin closed, so they were cancelled", errMCPEOFWatchdog, watchdogDelay))
			})
			transport.connection.waitForResponses()
			watchdog.Stop()
			if sessionCtx.Err() == nil {
				_ = session.Close()
			}
		case <-settled:
		}
	}()
	waited := make(chan error, 1)
	go func() { waited <- session.Wait() }()
	var waitErr error
	select {
	case waitErr = <-waited:
	case <-sessionCtx.Done():
		// session.Wait returns only once every handler has, and cancellation
		// reaches a handler only if it watches its context.
		select {
		case waitErr = <-waited:
		case <-time.After(cancelGrace):
		}
	}
	close(settled)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if cause := context.Cause(sessionCtx); cause != nil {
		return cause
	}
	return waitErr
}

// mcpDrainTransport observes the SDK's decoded Connection.Read boundary while
// retaining IOTransport's actual wire codec and writer. Wrapping the
// connection hides IOTransport's private sessionUpdated hook, which in pinned
// SDK v1.7.0 only drives the SDK's own refusal of batches at 2025-06-18 and
// later, so that refusal never runs here. mcpRecordLimitReader is therefore
// the only batch refusal: it rejects a '[' that begins any top-level value,
// at every protocol version.
type mcpDrainTransport struct {
	inner      mcp.Transport
	reader     *mcpRecordLimitReader
	caller     context.Context
	decodedEOF chan struct{}
	connection *mcpDrainConnection
}

func (t *mcpDrainTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	connection, err := t.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	t.connection = &mcpDrainConnection{Connection: connection, reader: t.reader, caller: t.caller, decodedEOF: t.decodedEOF, released: make(chan struct{}), changed: make(chan struct{}, 1)}
	return t.connection, nil
}

type mcpDrainConnection struct {
	mcp.Connection
	reader      *mcpRecordLimitReader
	caller      context.Context
	decodedEOF  chan struct{}
	released    chan struct{}
	releaseOnce sync.Once
	mu          sync.Mutex
	previous    *jsonrpc.Request
	accepted    int
	answered    int
	changed     chan struct{}
}

func (c *mcpDrainConnection) Read(ctx context.Context) (jsonrpc.Message, error) {
	// The SDK synchronously accepts a delivered request before invoking Read
	// again. A duplicate in-flight ID is cleared on that same Request object,
	// so inspecting it here counts only calls that can produce a response.
	c.mu.Lock()
	if c.previous != nil && c.previous.IsCall() {
		c.accepted++
	}
	c.previous = nil
	c.mu.Unlock()
	msg, err := c.Connection.Read(ctx)
	if err == nil {
		if req, ok := msg.(*jsonrpc.Request); ok {
			c.mu.Lock()
			c.previous = req
			c.mu.Unlock()
		}
	}
	// A final record cut off mid-value decodes as io.ErrUnexpectedEOF rather
	// than io.EOF. Once the reader has reached end of input it is the same
	// boundary: hold it until what was accepted before it is answered, and the
	// session still ends with the error.
	if (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) && c.caller.Err() == nil {
		select {
		case <-c.reader.EndOfInput():
			close(c.decodedEOF)
			select {
			case <-c.released:
			case <-c.caller.Done():
			}
		default:
		}
	}
	return msg, err
}

func (c *mcpDrainConnection) Write(ctx context.Context, msg jsonrpc.Message) error {
	err := c.Connection.Write(ctx, msg)
	if err != nil {
		c.releaseOnce.Do(func() { close(c.released) })
	} else if _, ok := msg.(*jsonrpc.Response); ok {
		c.mu.Lock()
		c.answered++
		select {
		case c.changed <- struct{}{}:
		default:
		}
		c.mu.Unlock()
	}
	return err
}

func (c *mcpDrainConnection) waitForResponses() {
	c.mu.Lock()
	for c.answered < c.accepted && c.caller.Err() == nil {
		changed := c.changed
		c.mu.Unlock()
		select {
		case <-changed:
		case <-c.caller.Done():
		case <-c.released:
		}
		c.mu.Lock()
		select {
		case <-c.released:
			c.mu.Unlock()
			return
		default:
		}
	}
	c.mu.Unlock()
}

func (c *mcpDrainConnection) Close() error {
	c.releaseOnce.Do(func() { close(c.released) })
	return c.Connection.Close()
}

// mcpNonClosingWriter leaves command-owned stdout open when the SDK closes its
// transport, and stops writing to it once runMCPStdio returns.
type mcpNonClosingWriter struct {
	inner io.Writer
	// turn is held across each write to inner, like a mutex that release can
	// stop waiting for.
	turn     chan struct{}
	released atomic.Bool
}

func newMCPNonClosingWriter(inner io.Writer) *mcpNonClosingWriter {
	return &mcpNonClosingWriter{inner: inner, turn: make(chan struct{}, 1)}
}

func (w *mcpNonClosingWriter) Write(p []byte) (int, error) {
	w.turn <- struct{}{}
	defer func() { <-w.turn }()
	if w.released.Load() {
		return 0, io.ErrClosedPipe
	}
	return w.inner.Write(p)
}

func (w *mcpNonClosingWriter) Close() error { return nil }

// release refuses every later write. It waits up to grace for a write already
// in progress, so everything written happens before the caller reads out; a
// session abandoned after mcpCancelGrace would otherwise still be writing. A
// write that outlasts grace is blocked, and waiting for it would keep the
// process from exiting, so it is left behind; writes queued behind it are
// still refused when they get their turn.
func (w *mcpNonClosingWriter) release(grace time.Duration) {
	w.released.Store(true)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case w.turn <- struct{}{}:
		<-w.turn
	case <-timer.C:
	}
}

// mcpRecordLimitReader bounds the bytes a single newline-delimited record may
// contribute before the stream is abandoned.
//
// The SDK decodes straight off the reader, so without this an unbounded line is
// an unbounded allocation in a process the user did not intend to hand a memory
// budget to. The limit is a stream guard, not a framer: it counts bytes since
// the last newline and fails the read. Its one JSON-level decision is refusing
// a batch, for which it tracks just enough structure (string and nesting
// state) to see where a top-level value begins; everything else is left to
// the SDK.
//
// It reports physical EOF to the SDK, where mcpDrainConnection delays only
// the decoded Connection.Read EOF until already delivered calls are answered.
type mcpRecordLimitReader struct {
	inner io.Reader
	limit int

	mu       sync.Mutex
	count    int
	records  int
	depth    int
	inString bool
	escaped  bool
	err      error

	eof     chan struct{}
	eofOnce sync.Once
}

// errMCPBatchUnsupported ends a session that sent a JSON-RPC batch.
var errMCPBatchUnsupported = errors.New("JSON-RPC batch requests are not supported")

func newMCPRecordLimitReader(inner io.Reader, limit int) *mcpRecordLimitReader {
	return &mcpRecordLimitReader{
		inner: inner,
		limit: limit,
		eof:   make(chan struct{}),
	}
}

// EndOfInput is closed once the wrapped reader has reported io.EOF.
func (r *mcpRecordLimitReader) EndOfInput() <-chan struct{} { return r.eof }

// Records reports how many newline-delimited records have been handed over.
func (r *mcpRecordLimitReader) Records() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.records
}

// Close implements io.ReadCloser and leaves the wrapped reader, which this
// type does not own, alone.
func (r *mcpRecordLimitReader) Close() error {
	return nil
}

func (r *mcpRecordLimitReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	failed := r.err
	r.mu.Unlock()
	if failed != nil {
		return 0, failed
	}
	n, err := r.inner.Read(p)
	r.mu.Lock()
	// A refusal hands over only the bytes before the one that broke a guard.
	// encoding/json's Decoder scans every byte a Read returned before it looks
	// at the error returned with them, so returning the violating byte, or
	// anything after it, would let the decoder dispatch the very value the
	// guard refused. r.err stays set, so every later Read reports it again.
	for i, b := range p[:n] {
		switch {
		case r.inString:
			switch {
			case r.escaped:
				r.escaped = false
			case b == '\\':
				r.escaped = true
			case b == '"':
				r.inString = false
			}
		case b == '"':
			r.inString = true
		case b == '{':
			r.depth++
		case b == '[' && r.depth == 0:
			// A '[' outside every object and string begins a top-level
			// value, and a top-level array is a JSON-RPC batch. The decoder
			// does not frame on newlines: any JSON whitespace separates two
			// values, so a batch can follow a CR, a space or a tab on the
			// same line, not only a newline. This server has never supported
			// batching, and the revisions it speaks from 2025-06-18 onward
			// removed it from the protocol; refusing it here refuses it at
			// every revision, rather than at whichever one the session
			// happens to have negotiated by the time the value is read.
			r.err = errMCPBatchUnsupported
			r.mu.Unlock()
			return i, r.err
		case b == '[':
			r.depth++
		case (b == '}' || b == ']') && r.depth > 0:
			r.depth--
		}
		if b == '\n' {
			if r.count > 0 {
				r.records++
			}
			r.count = 0
			continue
		}
		r.count++
		if r.count > r.limit {
			r.err = fmt.Errorf("JSON-RPC message exceeds maximum size of %d bytes", r.limit)
			r.mu.Unlock()
			return i, r.err
		}
	}
	if err == io.EOF && r.count > 0 {
		// A final record without a trailing newline is still a record.
		r.records++
		r.count = 0
	}
	r.mu.Unlock()
	if err == io.EOF {
		r.eofOnce.Do(func() { close(r.eof) })
		if n > 0 {
			// Hand the trailing bytes over first; the next call reports EOF.
			return n, nil
		}
		r.mu.Lock()
		r.err = io.EOF
		r.mu.Unlock()
		return 0, io.EOF
	}
	if err != nil {
		r.mu.Lock()
		r.err = err
		r.mu.Unlock()
	}
	return n, err
}

// mcpToolHandler binds one declared tool to the action that executes it.
func mcpToolHandler(name string, actions mcpActions) mcp.ToolHandler {
	return func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return callMCPTool(ctx, actions, name, request.Params.Arguments)
	}
}

// mcpRefuseElevatedInvite refuses, on the MCP surface (stdio and the remote
// control plane alike), an invitation that grants more than tailnet
// membership, unless the owner opted in with mcp.allow_elevated_invites in
// config.json. An agent calls these tools with the owner's stored credential,
// and a sentence asking it to confirm with the user is no barrier against a
// prompt-injected agent or a hostile remote principal, so the check is here,
// in code. The CLI, where a person types the command, keeps every role; cli
// is that command. A config.json that cannot be read refuses too.
func mcpRefuseElevatedInvite(what, cli string) error {
	cfg, err := config.LoadGlobalConfig()
	if err != nil {
		return err
	}
	if cfg.MCP != nil && cfg.MCP.AllowElevatedInvites {
		return nil
	}
	where := "config.json"
	if path, err := config.ConfigPath(); err == nil {
		where = path
	}
	return registry.CodedError{
		Code:    registry.CodeMCPElevatedInviteRefused,
		Message: fmt.Sprintf("%s grants more than tailnet membership, and through MCP that needs the owner's opt-in; nothing was sent", what),
		Next: []string{
			"Ask the user to run it from the CLI: " + cli,
			fmt.Sprintf(`Or the owner sets "allow_elevated_invites": true in the "mcp" object of %s to allow it through MCP`, where),
		},
		MessageOnly: true,
	}
}

// mcpUnknownToolError reports a tools/call for a tool the server does not
// declare, which the specification makes a protocol error.
func mcpUnknownToolError(tool string) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Unknown tool " + tool}
}

// mcpRequiredArgument pairs a required argument's name with its decoded value.
type mcpRequiredArgument struct {
	name, value string
}

// mcpArgumentsRefusal returns the tool error for arguments that do not fit the
// tool's input schema, or nil when they fit. The specification classes input
// validation errors as tool execution errors a model can use to correct
// itself, so this is a usage_error tool result whose message carries the
// strict decoder's reason (the unknown field, the field with the wrong type)
// or the missing field, not a protocol error that drops the reason.
func mcpArgumentsRefusal(tool string, decodeErr error, required ...mcpRequiredArgument) *mcp.CallToolResult {
	if decodeErr != nil {
		return makeMCPToolErrorResult(output.ErrUsage(fmt.Sprintf("invalid %s arguments: %v", tool, decodeErr)))
	}
	for _, argument := range required {
		if argument.value == "" {
			return makeMCPToolErrorResult(output.ErrUsage(fmt.Sprintf("invalid %s arguments: %s is required", tool, argument.name)))
		}
	}
	return nil
}

// callMCPTool decodes one tool's arguments and forwards to its action.
//
// Decoding is strict (DisallowUnknownFields) for every tool, so a client that
// invents a parameter is told so instead of having it silently dropped — which
// for a parameter like allow would mean a share exposed more widely than the
// caller asked for.
func executeMCPTool(ctx context.Context, actions mcpActions, name string, arguments json.RawMessage) (*mcp.CallToolResult, error) {
	var data any
	var err error
	// share, add and template_apply install the background service when it
	// is absent; their result reports an install as daemon_installed.
	var install *daemonInstallRecord
	switch name {
	case "share", "add", "template_apply", "recipe_apply":
		ctx, install = recordDaemonInstall(ctx)
	}
	switch name {
	case "guest_create", "guest_list", "guest_show", "guest_revoke":
		var args guestArguments
		decodeErr := decodePeopleMCPArguments(arguments, &args)
		required := []mcpRequiredArgument{}
		if name == "guest_create" {
			required = append(required, mcpRequiredArgument{"app", args.App}, mcpRequiredArgument{"for", args.For})
		}
		if name == "guest_show" || name == "guest_revoke" {
			required = append(required, mcpRequiredArgument{"id", args.ID})
		}
		if refusal := mcpArgumentsRefusal(name, decodeErr, required...); refusal != nil {
			return refusal, nil
		}
		data, err = actions.guest(ctx, name, args)
	case "extend":
		var args extendArguments
		decodeErr := decodeExtendMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal(name, decodeErr, mcpRequiredArgument{"service", args.Service}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.extend(ctx, args)
	case "requests_list":
		var args struct{}
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args)); refusal != nil {
			return refusal, nil
		}
		data, err = actions.requestsList(ctx)
	case "requests_approve", "requests_deny":
		var args requestDecisionArguments
		required := []mcpRequiredArgument{{"id", args.ID}}
		decodeErr := decodePeopleMCPArguments(arguments, &args)
		required[0] = mcpRequiredArgument{"id", args.ID}
		if name == "requests_approve" {
			required = append(required, mcpRequiredArgument{"for", args.For})
		}
		if refusal := mcpArgumentsRefusal(name, decodeErr, required...); refusal != nil {
			return refusal, nil
		}
		if (name == "requests_deny" && (args.For != "" || args.AckNever)) || (name == "requests_approve" && args.Reason != "") {
			return makeMCPToolErrorResult(output.ErrUsage("unexpected decision argument")), nil
		}
		data, err = actions.requestsDecide(ctx, args, name == "requests_approve")
	case "portal_enable":
		if actions.portalCheck != nil {
			if err := actions.portalCheck(ctx); err != nil {
				return makeMCPToolErrorResult(err), nil
			}
		}
		var args portalArguments
		if refusal := mcpArgumentsRefusal(name, decodePeopleMCPArguments(arguments, &args)); refusal != nil {
			return refusal, nil
		}
		var present map[string]json.RawMessage
		_ = json.Unmarshal(arguments, &present)
		_, args.GatewaySet = present["gateway"]
		_, args.GatewayPortsSet = present["gateway_ports"]
		_, args.GatewayTagSet = present["gateway_tag"]
		data, err = actions.portalChange(ctx, args, true)
	case "portal_route_add", "portal_route_remove":
		var args portalRouteArguments
		if refusal := mcpArgumentsRefusal(name, decodePeopleMCPArguments(arguments, &args), mcpRequiredArgument{"app", args.App}); refusal != nil {
			return refusal, nil
		}
		if name == "portal_route_remove" && (args.Port != 0 || args.AllowCrossOrigin) {
			return makeMCPToolErrorResult(output.ErrUsage("remove does not accept route options")), nil
		}
		data, err = actions.portalRouteChange(ctx, args, name == "portal_route_remove")
	case "portal_route_list":
		var args struct{}
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args)); refusal != nil {
			return refusal, nil
		}
		data, err = actions.portalRouteList()
	case "portal_disable":
		var args struct{}
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args)); refusal != nil {
			return refusal, nil
		}
		data, err = actions.portalChange(ctx, portalArguments{}, false)
	case "people_grant", "people_revoke":
		var args struct {
			Who      string `json:"who"`
			App      string `json:"app"`
			For      string `json:"for,omitempty"`
			AckNever bool   `json:"ack_never,omitempty"`
		}
		if refusal := mcpArgumentsRefusal(name, decodePeopleMCPArguments(arguments, &args), mcpRequiredArgument{"who", args.Who}, mcpRequiredArgument{"app", args.App}); refusal != nil {
			return refusal, nil
		}
		if name == "people_revoke" && (args.For != "" || args.AckNever) {
			return makeMCPToolErrorResult(output.ErrUsage("people_revoke does not accept for")), nil
		}
		data, err = actions.personApp(ctx, args.Who, args.App, args.For, name == "people_revoke", args.AckNever)
	case "app_restart":
		var args struct {
			App string `json:"app"`
		}
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args), mcpRequiredArgument{"app", args.App}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.appRestart(ctx, args.App)
	case "health_set":
		var args healthSetArguments
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args), mcpRequiredArgument{"app", args.App}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.healthSet(ctx, args)
	case "limits_set":
		var args limitsSetArguments
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args), mcpRequiredArgument{"app", args.App}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.limitsSet(ctx, args)
	case "callers_list":
		var args callersListArguments
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args)); refusal != nil {
			return refusal, nil
		}
		data, err = actions.callersList(args)
	case "callers_set":
		var args callersSetArguments
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args), mcpRequiredArgument{"app", args.App}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.callersSet(ctx, args)
	case "callers_clear":
		var args struct {
			App string `json:"app"`
		}
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args), mcpRequiredArgument{"app", args.App}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.callersClear(ctx, args.App)
	case "blocks_list":
		var args blocksListArguments
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args)); refusal != nil {
			return refusal, nil
		}
		if session, ok := mcpscope.FromContext(ctx); ok && session.Scope.Role != "owner" {
			args.Apps = append([]string{}, session.Scope.Apps...)
		}
		data, err = actions.blocksList(args)
	case "isolate":
		var args isolateArguments
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args), mcpRequiredArgument{"principal", args.Principal}, mcpRequiredArgument{"reason", args.Reason}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.isolate(ctx, args)
	case "freeze":
		var args freezeArguments
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args), mcpRequiredArgument{"reason", args.Reason}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.freeze(ctx, args)
	case "unblock":
		var args unblockArguments
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args), mcpRequiredArgument{"id", args.ID}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.unblock(ctx, args)
	case "mcp_audit":
		var args struct{}
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args)); refusal != nil {
			return refusal, nil
		}
		var entries []mcpaudit.Entry
		entries, err = actions.auditRead()
		data = map[string]any{"entries": entries}
	case "health":
		var args struct{}
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args)); refusal != nil {
			return refusal, nil
		}
		data, err = actions.status(ctx)
		if err == nil {
			var summary mcpStatusSummary
			err = reprojectJSON(data, &summary)
			data = map[string]any{"services": summary.Services}
		}
	case "people_add", "people_update":
		var args peopleArguments
		decodeErr := decodePeopleMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal(name, decodeErr, mcpRequiredArgument{"who", args.Who}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.peopleChange(ctx, args, name == "people_update")
	case "access_log", "access_summary":
		var args accessLogArguments
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args)); refusal != nil {
			return refusal, nil
		}
		if session, ok := mcpscope.FromContext(ctx); ok && session.Scope.Role != "owner" {
			args.allowedApps = append([]string{}, session.Scope.Apps...)
		}
		if name == "access_log" {
			data, err = actions.accessLog(args)
		} else {
			data, err = actions.accessSummary(args)
		}
	case "people_list":
		var args struct{}
		if refusal := mcpArgumentsRefusal(name, decodeMCPArguments(arguments, &args)); refusal != nil {
			return refusal, nil
		}
		data, err = actions.peopleList()
	case "people_remove":
		var args struct {
			Who       string            `json:"who"`
			Reconcile map[string]string `json:"reconcile_invites,omitempty"`
		}
		decodeErr := decodePeopleMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal(name, decodeErr, mcpRequiredArgument{"who", args.Who}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.peopleRemove(ctx, args.Who, args.Reconcile)
	case "share":
		var args struct {
			For             *string                 `json:"for,omitempty"`
			Until           *string                 `json:"until,omitempty"`
			AckNever        bool                    `json:"ack_never,omitempty"`
			PrintLinks      bool                    `json:"print_links,omitempty"`
			RequestLimits   *registry.RequestLimits `json:"request_limits,omitempty"`
			NoDaemonInstall bool                    `json:"no_daemon_install,omitempty"`
			Target          string                  `json:"target"`
			Name            string                  `json:"name,omitempty"`
			PreserveHost    bool                    `json:"preserve_host,omitempty"`
			Ephemeral       *bool                   `json:"ephemeral,omitempty"`
			Allow           []string                `json:"allow,omitempty"`
			Tags            []string                `json:"tags,omitempty"`
			Funnel          bool                    `json:"funnel,omitempty"`
			PublicAck       bool                    `json:"public_ack,omitempty"`
			FunnelTTL       *string                 `json:"funnel_ttl,omitempty"`
		}
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("share", decodeErr, mcpRequiredArgument{"target", args.Target}); refusal != nil {
			return refusal, nil
		}
		req := shareRequest{
			For: args.For, Until: args.Until, AckNever: args.AckNever, PrintLinks: args.PrintLinks,
			RequestLimits:   args.RequestLimits,
			NoDaemonInstall: args.NoDaemonInstall,
			Target:          args.Target,
			Name:            args.Name,
			Ephemeral:       true,
			PreserveHost:    args.PreserveHost,
			Allow:           args.Allow,
			Tags:            args.Tags,
			Funnel:          args.Funnel,
			PublicAck:       args.PublicAck,
		}
		if args.Ephemeral != nil {
			req.Ephemeral = *args.Ephemeral
		}
		if args.FunnelTTL != nil {
			req.FunnelTTL = *args.FunnelTTL
			req.FunnelTTLSet = true
		}
		data, err = actions.share(ctx, req)
	case "add":
		var args mcpAddArguments
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("add", decodeErr, mcpRequiredArgument{"name", args.Name}, mcpRequiredArgument{"type", args.Type}); refusal != nil {
			return refusal, nil
		}
		params, preserveFunnelExpiry, paramsErr := addParamsFromMCPArguments(args)
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(arguments, &fields)
		if paramsErr == nil {
			for _, key := range []string{"tags", "funnel", "ephemeral", "control_url"} {
				_, params.ExplicitFields[key] = fields[key]
			}
		}
		if paramsErr != nil {
			data, err = nil, paramsErr
		} else {
			data, err = actions.add(ctx, params, preserveFunnelExpiry)
		}
	case "list":
		var args struct{}
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("list", decodeErr); refusal != nil {
			return refusal, nil
		}
		data, err = actions.list(ctx)
	case "unshare":
		var args struct {
			Name string `json:"name"`
		}
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("unshare", decodeErr, mcpRequiredArgument{"name", args.Name}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.unshare(ctx, args.Name)
	case "status":
		var args struct{}
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("status", decodeErr); refusal != nil {
			return refusal, nil
		}
		data, err = actions.status(ctx)
	case "url":
		var args struct {
			Name string `json:"name"`
			Wait string `json:"wait,omitempty"`
		}
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("url", decodeErr, mcpRequiredArgument{"name", args.Name}); refusal != nil {
			return refusal, nil
		}
		wait, waitErr := parseMCPWait(args.Wait)
		if waitErr != nil {
			data, err = nil, waitErr
		} else {
			data, err = actions.url(ctx, args.Name, wait)
		}
	case "tags_list":
		var args struct{}
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("tags_list", decodeErr); refusal != nil {
			return refusal, nil
		}
		data, err = actions.tagsList()
	case "tags_set":
		var args struct {
			Service string `json:"service"`
			Tag     string `json:"tag"`
		}
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("tags_set", decodeErr, mcpRequiredArgument{"service", args.Service}, mcpRequiredArgument{"tag", args.Tag}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.tagsSet(ctx, args.Service, args.Tag)
	case "access_explain":
		var args accessExplainArguments
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("access_explain", decodeErr, mcpRequiredArgument{"service", args.Service}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.accessExplain(args)
	case "doctor":
		var args struct {
			ProbeExternal bool `json:"probe_external,omitempty"`
		}
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("doctor", decodeErr); refusal != nil {
			return refusal, nil
		}
		data, err = actions.doctor(ctx, args.ProbeExternal)
	case "logs":
		var args mcpLogsArguments
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("logs", decodeErr); refusal != nil {
			return refusal, nil
		}
		data, err = actions.logs(args)
	case "invite_user":
		var args struct {
			Email     string `json:"email"`
			Role      string `json:"role,omitempty"`
			PrintLink bool   `json:"print_link,omitempty"`
		}
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("invite_user", decodeErr, mcpRequiredArgument{"email", args.Email}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.inviteUser(ctx, args.Email, args.Role, args.PrintLink)
	case "invite_device":
		var args mcpInviteDeviceArguments
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("invite_device", decodeErr, mcpRequiredArgument{"service", args.Service}, mcpRequiredArgument{"email", args.Email}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.inviteDevice(ctx, args)
	case "invite_list":
		var args struct {
			ShowURLs bool `json:"show_urls,omitempty"`
		}
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("invite_list", decodeErr); refusal != nil {
			return refusal, nil
		}
		data, err = actions.inviteList(ctx, args.ShowURLs)
	case "invite_revoke":
		var args struct {
			Kind     string `json:"kind"`
			InviteID string `json:"invite_id"`
		}
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("invite_revoke", decodeErr, mcpRequiredArgument{"kind", args.Kind}, mcpRequiredArgument{"invite_id", args.InviteID}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.inviteRevoke(ctx, args.Kind, args.InviteID)
	case "invite_resend":
		var args struct {
			Kind     string `json:"kind"`
			InviteID string `json:"invite_id"`
		}
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("invite_resend", decodeErr, mcpRequiredArgument{"kind", args.Kind}, mcpRequiredArgument{"invite_id", args.InviteID}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.inviteResend(ctx, args.Kind, args.InviteID)
	case "apps_detect", "recipe_list", "recipe_plan", "recipe_apply":
		var refusal *mcp.CallToolResult
		data, refusal, err = callRecipeMCPTool(ctx, actions, name, arguments)
		if refusal != nil {
			return refusal, nil
		}
	case "template_list":
		var args struct{}
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("template_list", decodeErr); refusal != nil {
			return refusal, nil
		}
		data, err = actions.templateList()
	case "template_plan":
		var args struct {
			Name string `json:"name"`
		}
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("template_plan", decodeErr, mcpRequiredArgument{"name", args.Name}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.templatePlan(args.Name)
	case "template_apply":
		var args struct {
			NoDaemonInstall bool   `json:"no_daemon_install,omitempty"`
			Name            string `json:"name"`
		}
		decodeErr := decodeMCPArguments(arguments, &args)
		if refusal := mcpArgumentsRefusal("template_apply", decodeErr, mcpRequiredArgument{"name", args.Name}); refusal != nil {
			return refusal, nil
		}
		data, err = actions.templateApply(ctx, args.Name, args.NoDaemonInstall)
	default:
		// Unreachable through the SDK, which rejects an unregistered tool name
		// with the same -32602 before any handler runs. Kept so a tool added to
		// mcpToolDefinitions without a case here fails loudly instead of
		// answering with a zero value.
		return nil, mcpUnknownToolError(name)
	}
	if install != nil && install.installed != nil {
		if err != nil {
			return makeMCPToolErrorResult(err, *install.installed), nil
		}
		data, err = withDaemonInstalled(data, *install.installed)
	}
	return makeMCPToolResult(data, err), nil
}

// withDaemonInstalled adds daemon_installed to a tool's result object.
func withDaemonInstalled(data any, installed DaemonInstalled) (any, error) {
	encoded, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(encoded, &result); err != nil {
		return nil, err
	}
	if result == nil {
		result = map[string]any{}
	}
	result["daemon_installed"] = installed
	return result, nil
}

func decodeMCPArguments(raw json.RawMessage, target any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage("{}")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("multiple JSON values")
	}
	return nil
}

// makeMCPToolResult renders one action's return value as a tool result. The
// text content is the exact json.Marshal of the value, which is what makes an
// MCP payload byte-comparable with the same struct inside a `--json` envelope.
func makeMCPToolResult(data any, callErr error) *mcp.CallToolResult {
	if callErr != nil {
		return makeMCPToolErrorResult(callErr)
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return makeMCPToolErrorResult(err)
	}
	structured := map[string]any{}
	if err := json.Unmarshal(encoded, &structured); err != nil {
		return makeMCPToolErrorResult(err)
	}
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: string(encoded)}},
		StructuredContent: structured,
	}
}

// makeMCPToolErrorResult reports a refusal the way the CLI reports it: the
// --json envelope's error object (code, message, next, data), as the JSON text
// of a tool result, so the model reads the stable code and next steps on every
// client. It is a tool result rather than a protocol error so the model can
// act on it. It carries no structuredContent: every tool declares a closed
// output schema for its success payload, the specification requires
// structured results to conform to it, and a client that validates them (the
// TypeScript SDK's whole v1 line) would throw the refusal away.
func makeMCPToolErrorResult(err error, installed ...DaemonInstalled) *mcp.CallToolResult {
	failure := output.NewFailureForError("", err).Error
	if len(installed) > 0 {
		data, mergeErr := withDaemonInstalled(failure.Data, installed[0])
		if mergeErr != nil {
			// Match the existing fallback for unencodable failure data while
			// retaining the verified installation receipt.
			data = map[string]any{"daemon_installed": installed[0]}
		}
		failure.Data = data
	}
	encoded, marshalErr := json.Marshal(failure)
	if marshalErr != nil {
		// Data that cannot be encoded is dropped, never the code and next steps.
		failure.Data = nil
		encoded, _ = json.Marshal(failure)
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(encoded)}},
		IsError: true,
	}
}

// mcpHelpToolsToken marks where `tslink mcp --help` names the registered tools.
const mcpHelpToolsToken = "@MCP_TOOLS@"

// mcpRegisteredToolNames returns the tool names of the one registry, in
// registration order.
func mcpRegisteredToolNames() []string {
	names := make([]string, 0, len(mcpToolDefinitions))
	for _, definition := range mcpToolDefinitions {
		names = append(names, definition.Name)
	}
	return names
}

// mcpRenderHelpTools fills mcpHelpToolsToken in a help template. With no names
// it points at tools/list instead of listing anything, which is what the
// command's Long field holds until help is actually printed.
func mcpRenderHelpTools(template string, names []string) string {
	var section string
	if len(names) == 0 {
		section = `Send a tools/list request to "tslink mcp" to see the current set.`
	} else {
		section = fmt.Sprintf("The server exposes %d tools (a reduced --scope lists fewer; a tools/list\nrequest returns the set for the session):\n\n%s", len(names), mcpWrapNames(names, "  ", 78))
	}
	return strings.ReplaceAll(template, mcpHelpToolsToken, section)
}

// mcpWrapNames lays names out comma-separated, wrapped at width columns.
func mcpWrapNames(names []string, indent string, width int) string {
	var b strings.Builder
	line := indent
	for i, name := range names {
		word := name
		if i < len(names)-1 {
			word += ","
		}
		if line != indent && len(line)+1+len(word) > width {
			b.WriteString(line)
			b.WriteByte('\n')
			line = indent
		}
		if line != indent {
			line += " "
		}
		line += word
	}
	b.WriteString(line)
	return b.String()
}

func init() {
	var scopeRole, scopeApps, scopeMax string
	var scopeInventory bool
	mcpLong := `Run a local Model Context Protocol server using newline-delimited JSON-RPC
over stdin/stdout. ` + mcpHelpToolsToken + `

Protocol handling comes from the official Go SDK, so this server speaks the
current MCP revision ` + mcpProtocolVersion + ` and negotiates down to any of
` + strings.Join(mcpSupportedProtocolVersions, ", ") + `. A ` + mcpProtocolVersion + ` client sends its version
in each request's _meta and needs no handshake; an older client negotiates one
with initialize.

Daemon lifecycle, installation, login/logout and configuration are deliberately
not exposed; use the CLI for those. Log reading is exposed read-only through the
logs tool, which bounds and redacts what it returns.

The MCP process itself opens no network listener. Invoking share, add or
template_apply installs the background service when absent unless no_daemon_install
is true; announcements go to stderr, and the tool result reports the install as
daemon_installed. This starts the separate TSLink daemon
and its requested tsnet services. share and add with
funnel true publish to the public internet, unshare deletes a service's tailnet
device and local node state, and the invite_* tools send or cancel real
invitations through the Tailscale API, so a client should confirm those with
its user first. Every tool declares readOnlyHint, destructiveHint,
idempotentHint and openWorldHint. Protocol frames are written only to stdout;
diagnostics and logs are written only to stderr.

The local OS user is owner by default. Use --scope viewer --apps photos for a
reduced session, or --scope app-operator/people-manager with --apps and optional
--max-duration (default 24h). A viewer may explicitly opt into --inventory.
Tool arguments cannot widen a session. These flags restrict MCP, not an agent's
shell or filesystem. See docs/mcp-scopes.md. Mutations create durable receipts
readable by the owner through mcp_audit or tslink mcp-audit --json.

When stdin closes, requests already read still get their answers before the
server exits. The url tool's wait is capped at ` + mcpMaxURLWait.String() + `, and a call still
running ` + mcpEOFWatchdogDelay.String() + ` after stdin closed is cancelled and the command exits
non-zero. SIGINT or SIGTERM cancels the calls in flight, so a share still
waiting for its URL is rolled back; a second signal exits at once.

Some inputs end the session and drop the answers of calls still in flight,
and nothing after them is read: malformed JSON, a JSON value that is not a
JSON-RPC message, a JSON-RPC batch, and a record longer than ` + fmt.Sprint(mcpMaxRecordBytes) + ` bytes.
A request that reuses the id of a call still in flight gets no answer.`
	mcpCmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run the TSLink MCP server over stdio",
		Long:  mcpRenderHelpTools(mcpLong, nil),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if jsonOutput(cmd) {
				fmt.Fprintln(cmd.ErrOrStderr(), "Error: --json is not valid with tslink mcp; stdout is reserved for JSON-RPC frames")
				return output.SilentExit(output.ExitUsage)
			}
			if err := shareEnsureDirFn(); err != nil {
				return err
			}
			paths, err := resolveSharePaths()
			if err != nil {
				return err
			}
			session, err := mcpStdioScope(scopeRole, scopeApps, scopeMax, scopeInventory)
			if err != nil {
				return output.ErrUsage(err.Error())
			}
			actions := defaultMCPActions(paths, cmd.ErrOrStderr())
			actions.session = &session
			return runMCPCommand(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), actions)
		},
	}
	// The tool list is read from mcpToolDefinitions when help is printed, not
	// when this command is built: the registry is filled by init functions in
	// several files, some of which run after this one.
	mcpCmd.SetHelpFunc(func(c *cobra.Command, args []string) {
		c.Long = mcpRenderHelpTools(mcpLong, mcpRegisteredToolNames())
		rootCmd.HelpFunc()(c, args)
	})
	mcpCmd.Flags().StringVar(&scopeRole, "scope", "owner", "MCP role: owner, viewer, app-operator or people-manager")
	mcpCmd.Flags().StringVar(&scopeApps, "apps", "", "Comma-separated apps visible to the reduced MCP session")
	mcpCmd.Flags().StringVar(&scopeMax, "max-duration", "", "Maximum per-app people grant duration (reduced operator default: 24h)")
	mcpCmd.Flags().BoolVar(&scopeInventory, "inventory", false, "Explicitly allow a viewer to read all app inventory")
	rootCmd.AddCommand(mcpCmd)
}

// runMCPCommand is the body of `tslink mcp`: one stdio session that SIGINT or
// SIGTERM cancels rather than kills, so handlers see the cancellation and
// their deferred rollbacks run (executeShare removes a share it registered
// and is still waiting on). Two fallbacks keep a handler that ignores its
// context from holding the process: runMCPStdio waits only mcpCancelGrace for
// it, and the first signal restores the default disposition, so a second one
// terminates at once. No other command's signal handling changes.
func runMCPCommand(parent context.Context, in io.Reader, out io.Writer, actions mcpActions) error {
	if parent == nil {
		parent = context.Background()
	}
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		stop()
	}()
	if err := runMCPStdio(ctx, in, out, actions); err != nil {
		if cause := context.Cause(ctx); cause != nil && errors.Is(err, context.Canceled) {
			// Name the signal rather than a bare "context canceled".
			err = cause
		}
		return fmt.Errorf("mcp stdio: %w", err)
	}
	return nil
}
