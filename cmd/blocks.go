package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/duration"
	"github.com/anydoor7/tslink/internal/mcpaudit"
	"github.com/anydoor7/tslink/internal/mcpscope"
	"github.com/anydoor7/tslink/internal/output"
	"github.com/anydoor7/tslink/internal/registry"
	"github.com/spf13/cobra"
)

var blocksNowFn = time.Now

// BlockView is one stored block with its runtime state.
type BlockView struct {
	registry.Block
	State string `json:"state"`
}

type BlocksListResult struct {
	Blocks []BlockView `json:"blocks"`
}

// BlockWriteResult is the outcome of isolate, freeze or unblock.
type BlockWriteResult struct {
	Changed       bool       `json:"changed"`
	Revision      uint64     `json:"revision,omitempty"`
	Block         *BlockView `json:"block,omitempty"`
	DaemonRunning bool       `json:"daemon_running"`
	Applied       bool       `json:"applied"`
	Message       string     `json:"message,omitempty"`
	AuditWarning  string     `json:"audit_warning,omitempty"`
}

type blocksListArguments struct {
	Apps []string `json:"apps,omitempty"`
}

type isolateArguments struct {
	Principal string   `json:"principal"`
	Apps      []string `json:"apps,omitempty"`
	Pools     []string `json:"pools,omitempty"`
	All       bool     `json:"all,omitempty"`
	For       string   `json:"for,omitempty"`
	Reason    string   `json:"reason"`
}

type freezeArguments struct {
	Apps   []string `json:"apps,omitempty"`
	Pools  []string `json:"pools,omitempty"`
	All    bool     `json:"all,omitempty"`
	For    string   `json:"for,omitempty"`
	Reason string   `json:"reason"`
}

type unblockArguments struct {
	ID string `json:"id"`
}

func blockViewFor(b registry.Block, now time.Time) BlockView {
	v := BlockView{Block: b, State: "active"}
	if b.Expired || (b.ExpiresAt != nil && !now.Before(*b.ExpiresAt)) {
		v.State = "expired"
	}
	return v
}

func blockVisibleToApps(b registry.Block, apps []string) bool {
	if b.Scope.All {
		return true
	}
	for _, app := range apps {
		if b.Covers(app) {
			return true
		}
	}
	return false
}

func listBlocks(regPath string, args blocksListArguments) (BlocksListResult, error) {
	reg, _, err := registry.LoadForRuntime(regPath)
	if err != nil {
		return BlocksListResult{}, err
	}
	now := blocksNowFn()
	out := BlocksListResult{Blocks: []BlockView{}}
	for _, b := range reg.Blocks {
		if len(args.Apps) > 0 && !blockVisibleToApps(b, args.Apps) {
			continue
		}
		out.Blocks = append(out.Blocks, blockViewFor(b, now))
	}
	return out, nil
}

func authorizeBlockScope(ctx context.Context, scope registry.BlockScope) error {
	if scope.All || len(scope.Pools) > 0 {
		if s, ok := mcpscope.FromContext(ctx); ok && s.Scope.Role != "owner" {
			return mcpscope.Denied{}
		}
	}
	if s, ok := mcpscope.FromContext(ctx); ok {
		if s.Scope.Role == "owner" {
			return nil
		}
		if s.Scope.Role == "app-operator" {
			for _, app := range scope.Apps {
				if !s.Scope.AllowsApp(app) {
					return mcpscope.Denied{}
				}
			}
			return nil
		}
		return mcpscope.Denied{}
	}
	return nil
}

func authorizeUnblock(ctx context.Context) error {
	if s, ok := mcpscope.FromContext(ctx); ok && s.Scope.Role != "owner" {
		return mcpscope.Denied{}
	}
	return nil
}

func blockActor(ctx context.Context) string {
	if s, ok := mcpscope.FromContext(ctx); ok {
		return s.Who
	}
	return mcpLocalActor()
}

func blockExpiry(forValue string, now time.Time) (*time.Time, error) {
	if forValue == "" {
		return nil, nil
	}
	l, err := (duration.Policy{}).Resolve(forValue, duration.TailnetMember, false, now, time.Local)
	if err != nil || l.Deadline == nil {
		return nil, output.ErrUsage("for must be a positive duration such as 1h")
	}
	return l.Deadline, nil
}

// blockCapabilities is what the running daemon must advertise to enforce a
// block on scope: a pool scope also needs route pools.
func blockCapabilities(scope registry.BlockScope) []string {
	if len(scope.Pools) > 0 {
		return []string{callerpolicy.CapabilityBlocks, callerpolicy.CapabilityPools}
	}
	return []string{callerpolicy.CapabilityBlocks}
}

func buildBlockScope(apps, pools []string, all bool) (registry.BlockScope, error) {
	if all {
		if len(apps) > 0 || len(pools) > 0 {
			return registry.BlockScope{}, output.ErrUsage("--all cannot be combined with --app or --pool")
		}
		return registry.BlockScope{All: true}, nil
	}
	if len(apps) == 0 && len(pools) == 0 {
		return registry.BlockScope{}, output.ErrUsage("name at least one app with --app, a pool with --pool, or --all")
	}
	return registry.BlockScope{Apps: apps, Pools: pools}, nil
}

func writeBlock(ctx context.Context, regPath, action string, change registry.PolicyChange, outcome capabilityGateOutcome, confirmID string, auditSubject string) (BlockWriteResult, error) {
	result := BlockWriteResult{Changed: change.Changed, Revision: change.Revision, DaemonRunning: !outcome.DaemonNotRunning}
	if change.Block != nil {
		v := blockViewFor(*change.Block, blocksNowFn())
		result.Block = &v
	}
	if !change.Changed {
		result.Message = "Nothing changed; the stored blocks already matched."
		return result, nil
	}
	app := ""
	if change.Block != nil && len(change.Block.Scope.Apps) == 1 {
		app = change.Block.Scope.Apps[0]
	} else if change.Block != nil && change.Block.Scope.All {
		app = "all"
	}
	if auditErr := mcpaudit.RecordChange(ctx, regPath, mcpaudit.Surface(ctx), blockActor(ctx), blocksNowFn(), mcpaudit.Change{Action: action, App: app, Subject: auditSubject}); auditErr != nil {
		result.AuditWarning = auditErr.Error()
	}
	var err error
	result.Applied, result.Message, err = confirmSavedPolicy(change.Revision, confirmID, result.DaemonRunning)
	return result, err
}

// confirmSavedPolicy reports a saved policy write: confirmed applied by the
// running daemon, pending, or waiting for the daemon to start.
func confirmSavedPolicy(revision uint64, confirmID string, daemonRunning bool) (applied bool, message string, err error) {
	if !daemonRunning {
		return false, "Saved. TSLink is not running; the change applies when the daemon starts (tslink install or tslink serve).", nil
	}
	msg, err := confirmPolicyWrite(revision, confirmID, true)
	return err == nil, "Saved. " + msg, err
}

func isolateContext(ctx context.Context, regPath string, args isolateArguments) (BlockWriteResult, error) {
	scope, err := buildBlockScope(args.Apps, args.Pools, args.All)
	if err != nil {
		return BlockWriteResult{}, err
	}
	if err := authorizeBlockScope(ctx, scope); err != nil {
		return BlockWriteResult{}, err
	}
	expiresAt, err := blockExpiry(args.For, blocksNowFn())
	if err != nil {
		return BlockWriteResult{}, err
	}
	var change registry.PolicyChange
	outcome, err := withCapabilityGate(blockCapabilities(scope), func() error {
		var werr error
		change, werr = registry.AddBlock(ctx, regPath, registry.BlockRequest{
			Kind:      registry.BlockKindIsolate,
			Principal: args.Principal,
			Scope:     scope,
			Reason:    args.Reason,
			By:        blockActor(ctx),
			ExpiresAt: expiresAt,
			Now:       blocksNowFn(),
			Authorize: func(reg *registry.Registry) error { return authorizeBlockScope(ctx, scope) },
		})
		return werr
	})
	if err != nil {
		return BlockWriteResult{}, blocksErrorHints(err)
	}
	blockID := ""
	if change.Block != nil {
		blockID = change.Block.ID
	}
	return writeBlock(ctx, regPath, "isolate", change, outcome, blockID, args.Principal)
}

func freezeContext(ctx context.Context, regPath string, args freezeArguments) (BlockWriteResult, error) {
	scope, err := buildBlockScope(args.Apps, args.Pools, args.All)
	if err != nil {
		return BlockWriteResult{}, err
	}
	if err := authorizeBlockScope(ctx, scope); err != nil {
		return BlockWriteResult{}, err
	}
	expiresAt, err := blockExpiry(args.For, blocksNowFn())
	if err != nil {
		return BlockWriteResult{}, err
	}
	var change registry.PolicyChange
	outcome, err := withCapabilityGate(blockCapabilities(scope), func() error {
		var werr error
		change, werr = registry.AddBlock(ctx, regPath, registry.BlockRequest{
			Kind:      registry.BlockKindFreeze,
			Scope:     scope,
			Reason:    args.Reason,
			By:        blockActor(ctx),
			ExpiresAt: expiresAt,
			Now:       blocksNowFn(),
			Authorize: func(reg *registry.Registry) error { return authorizeBlockScope(ctx, scope) },
		})
		return werr
	})
	if err != nil {
		return BlockWriteResult{}, blocksErrorHints(err)
	}
	blockID := ""
	if change.Block != nil {
		blockID = change.Block.ID
	}
	subject := strings.Join(args.Apps, ",")
	if args.All {
		subject = "all"
	}
	return writeBlock(ctx, regPath, "freeze", change, outcome, blockID, subject)
}

func unblockContext(ctx context.Context, regPath string, args unblockArguments) (BlockWriteResult, error) {
	if err := authorizeUnblock(ctx); err != nil {
		return BlockWriteResult{}, err
	}
	// Audit asymmetry: a stop is never held back by the audit journal, but
	// lifting one is refused unless its intent is on disk first.
	intent := mcpaudit.Change{Action: "unblock", Subject: args.ID}
	if err := mcpaudit.RecordIntent(ctx, regPath, mcpaudit.Surface(ctx), blockActor(ctx), blocksNowFn(), intent); err != nil {
		return BlockWriteResult{}, err
	}
	var change registry.PolicyChange
	outcome, err := withCapabilityGate([]string{callerpolicy.CapabilityBlocks}, func() error {
		var werr error
		change, werr = registry.RemoveBlock(ctx, regPath, args.ID, func(reg *registry.Registry, b registry.Block) error {
			return authorizeUnblock(ctx)
		})
		return werr
	})
	if err != nil {
		return BlockWriteResult{}, blocksErrorHints(err)
	}
	return writeBlock(ctx, regPath, "unblock", change, outcome, "", args.ID)
}

func blocksErrorHints(err error) error {
	var coded registry.CodedError
	if !errors.As(err, &coded) || len(coded.Next) > 0 {
		return err
	}
	switch coded.Code {
	case registry.CodeInvalidBlock:
		coded.Next = []string{"tslink isolate --help", "tslink freeze --help"}
	case registry.CodeBlockNotFound:
		coded.Next = []string{"tslink blocks list"}
	default:
		return err
	}
	return coded
}

func formatBlockView(out io.Writer, v BlockView) {
	fmt.Fprintf(out, "%s %s %s", v.ID, v.Kind, v.State)
	if v.Principal != "" {
		fmt.Fprintf(out, " %s", v.Principal)
	}
	scope := "all"
	if !v.Scope.All {
		parts := append(slices.Clone(v.Scope.Apps), v.Scope.Pools...)
		scope = strings.Join(parts, ",")
	}
	fmt.Fprintf(out, " scope %s", scope)
	fmt.Fprintf(out, " %q", v.Reason)
	if v.ExpiresAt != nil {
		fmt.Fprintf(out, " until %s", v.ExpiresAt.Format(time.RFC3339))
	}
	fmt.Fprintln(out)
}

func formatBlockWrite(out io.Writer, r BlockWriteResult) {
	if r.Block != nil {
		formatBlockView(out, *r.Block)
	}
	if r.AuditWarning != "" {
		fmt.Fprintf(out, "Audit warning: %s\n", r.AuditWarning)
	}
	if r.Message != "" {
		fmt.Fprintln(out, r.Message)
	}
}

func blocksWriteCommand(command string, run func(cmd *cobra.Command, args []string, regPath string) (BlockWriteResult, error)) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		regPath, err := registryPathFn()
		if err != nil {
			return err
		}
		result, err := run(cmd, args, regPath)
		if jsonOutput(cmd) {
			output.Success(command, result)
		} else {
			formatBlockWrite(cmd.OutOrStdout(), result)
		}
		return err
	}
}

func init() {
	isolate := &cobra.Command{
		Use:   "isolate <principal>",
		Short: "Block a machine caller from reaching one or more apps",
		Long:  "Record an isolate block that refuses a tagged node or machine principal in the named scope. Scope needs --app (repeatable), --pool or --all; --all and pool scopes need the owner.",
		Args:  cobra.ExactArgs(1),
		RunE: blocksWriteCommand("isolate", func(cmd *cobra.Command, a []string, regPath string) (BlockWriteResult, error) {
			reason, _ := cmd.Flags().GetString("reason")
			if reason == "" {
				return BlockWriteResult{}, output.ErrUsage("--reason is required")
			}
			apps, _ := cmd.Flags().GetStringArray("app")
			pools, _ := cmd.Flags().GetStringArray("pool")
			all, _ := cmd.Flags().GetBool("all")
			forVal, _ := cmd.Flags().GetString("for")
			return isolateContext(cmd.Context(), regPath, isolateArguments{Principal: a[0], Apps: apps, Pools: pools, All: all, For: forVal, Reason: reason})
		}),
	}
	isolate.Flags().StringArray("app", nil, "App in scope (repeatable)")
	isolate.Flags().StringArray("pool", nil, "Route pool in scope (repeatable; owner only)")
	isolate.Flags().Bool("all", false, "Block the principal on every app (owner only)")
	isolate.Flags().String("for", "", "Block lifetime from now, such as 1h")
	isolate.Flags().String("reason", "", "Human reason recorded in the registry and audit")

	freeze := &cobra.Command{
		Use:   "freeze [<app>]",
		Short: "Stop every caller from reaching an app, pool or the whole gateway",
		Long:  "Record a freeze block that refuses every caller in the named scope. Pass an app name, or --pool, or --all. Pool and all scopes need the owner.",
		Args:  cobra.MaximumNArgs(1),
		RunE: blocksWriteCommand("freeze", func(cmd *cobra.Command, a []string, regPath string) (BlockWriteResult, error) {
			reason, _ := cmd.Flags().GetString("reason")
			if reason == "" {
				return BlockWriteResult{}, output.ErrUsage("--reason is required")
			}
			apps, _ := cmd.Flags().GetStringArray("app")
			pools, _ := cmd.Flags().GetStringArray("pool")
			all, _ := cmd.Flags().GetBool("all")
			if len(a) == 1 {
				apps = append(apps, a[0])
			}
			forVal, _ := cmd.Flags().GetString("for")
			return freezeContext(cmd.Context(), regPath, freezeArguments{Apps: apps, Pools: pools, All: all, For: forVal, Reason: reason})
		}),
	}
	freeze.Flags().StringArray("app", nil, "App in scope (repeatable)")
	freeze.Flags().StringArray("pool", nil, "Route pool in scope (repeatable; owner only)")
	freeze.Flags().Bool("all", false, "Freeze every app (owner only)")
	freeze.Flags().String("for", "", "Block lifetime from now, such as 1h")
	freeze.Flags().String("reason", "", "Human reason recorded in the registry and audit")

	unblock := &cobra.Command{
		Use:   "unblock <id>",
		Short: "Remove one block (owner only)",
		Args:  cobra.ExactArgs(1),
		RunE: blocksWriteCommand("unblock", func(cmd *cobra.Command, a []string, regPath string) (BlockWriteResult, error) {
			return unblockContext(cmd.Context(), regPath, unblockArguments{ID: a[0]})
		}),
	}

	group := &cobra.Command{
		Use:   "blocks",
		Short: "List active kill-switch blocks",
		Args:  cobra.NoArgs,
		RunE:  runCommandGroup,
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "Show every block, its scope and state",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, a []string) error {
			regPath, err := registryPathFn()
			if err != nil {
				return err
			}
			result, err := listBlocks(regPath, blocksListArguments{})
			if err != nil {
				return err
			}
			if jsonOutput(cmd) {
				output.Success("blocks list", result)
				return nil
			}
			if len(result.Blocks) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No blocks recorded.")
			}
			for _, v := range result.Blocks {
				formatBlockView(cmd.OutOrStdout(), v)
			}
			return nil
		},
	}
	group.AddCommand(list, denyPortsCommand())

	rootCmd.AddCommand(isolate, freeze, unblock, group)

	blockViewProps := func() map[string]any {
		return map[string]any{
			"id": map[string]any{"type": "string"}, "kind": map[string]any{"type": "string", "enum": []string{"isolate", "freeze"}},
			"principal": map[string]any{"type": "string"}, "scope": nestedObjectSchema("Apps, pools or all"),
			"reason": map[string]any{"type": "string"}, "by": map[string]any{"type": "string"},
			"revision": map[string]any{"type": "integer"}, "created_at": map[string]any{"type": "string", "format": "date-time"},
			"expires_at": map[string]any{"type": "string", "format": "date-time"}, "expired": map[string]any{"type": "boolean"},
			"state": map[string]any{"type": "string", "enum": []string{"active", "expired"}},
		}
	}
	writeOutput := map[string]any{
		"changed": map[string]any{"type": "boolean"}, "revision": map[string]any{"type": "integer"},
		"block": nestedObjectSchema("The created or removed block"), "daemon_running": map[string]any{"type": "boolean"},
		"applied": map[string]any{"type": "boolean"}, "message": map[string]any{"type": "string"},
		"audit_warning": map[string]any{"type": "string"},
	}
	writeOutputSchema := objectSchema(writeOutput, "changed", "daemon_running", "applied")

	mcpToolHints["blocks_list"] = mcpHints(true, false, true, false)
	mcpToolHints["isolate"] = mcpHints(false, true, true, false)
	mcpToolHints["freeze"] = mcpHints(false, true, true, false)
	mcpToolHints["unblock"] = mcpHints(false, true, true, false)

	scopeSchema := map[string]any{
		"apps": stringArraySchema(), "pools": stringArraySchema(),
		"all": map[string]any{"type": "boolean"},
	}
	mcpToolDefinitions = append(mcpToolDefinitions,
		mcpToolDefinition{
			Name:        "blocks_list",
			Description: "List kill-switch blocks with their scope, reason and active|expired state. Reduced roles see only blocks touching their apps.",
			InputSchema: objectSchema(map[string]any{}),
			OutputSchema: objectSchema(map[string]any{
				"blocks": map[string]any{"type": "array", "items": objectSchema(blockViewProps(), "id", "kind", "scope", "reason", "state")},
			}, "blocks"),
		},
		mcpToolDefinition{
			Name: "isolate",
			Description: "Isolate one machine principal from an app scope. Needs a non-empty reason. App-operator may act only within its apps; --all and pool scopes need the owner. " +
				"A running daemon without the blocks capability refuses the write (daemon_upgrade_required).",
			InputSchema: objectSchema(map[string]any{
				"principal": map[string]any{"type": "string", "minLength": 1},
				"apps":      stringArraySchema(), "pools": stringArraySchema(),
				"all": map[string]any{"type": "boolean"}, "for": map[string]any{"type": "string"}, "reason": map[string]any{"type": "string", "minLength": 1},
			}, "principal", "reason"),
			OutputSchema: writeOutputSchema,
		},
		mcpToolDefinition{
			Name:        "freeze",
			Description: "Freeze every caller in an app scope. Needs a non-empty reason. App-operator may act only within its apps; pool and all scopes need the owner.",
			InputSchema: objectSchema(map[string]any{
				"apps": scopeSchema["apps"], "pools": scopeSchema["pools"],
				"all": map[string]any{"type": "boolean"}, "for": map[string]any{"type": "string"}, "reason": map[string]any{"type": "string", "minLength": 1},
			}, "reason"),
			OutputSchema: writeOutputSchema,
		},
		mcpToolDefinition{
			Name:         "unblock",
			Description:  "Remove one block by id. Owner only; the audit intent must commit before the registry write.",
			InputSchema:  objectSchema(map[string]any{"id": map[string]any{"type": "string", "minLength": 1}}, "id"),
			OutputSchema: writeOutputSchema,
		},
	)
}
