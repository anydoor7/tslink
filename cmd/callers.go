package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/mcpaudit"
	"github.com/anydoor7/tslink/internal/mcpscope"
	"github.com/anydoor7/tslink/internal/output"
	"github.com/anydoor7/tslink/internal/registry"
	"github.com/spf13/cobra"
)

// maxCallerRulesFileBytes bounds a --rules-file document; the rule count
// bound itself is callerpolicy's.
const maxCallerRulesFileBytes = 1 << 20

// callersNowFn is the clock of callers list states and relative lifetimes.
var callersNowFn = time.Now

// CallerRuleView is one stored rule with its stable ordinal and the state the
// gate would see now.
type CallerRuleView struct {
	Ordinal string `json:"ordinal"`
	callerpolicy.Rule
	Deadline *time.Time `json:"deadline,omitempty"`
	State    string     `json:"state"`
}

// CallersView is the caller policy of one service.
type CallersView struct {
	App          string           `json:"app"`
	CallerMode   string           `json:"caller_mode"`
	Rules        []CallerRuleView `json:"rules"`
	MachineNodes []string         `json:"machine_nodes"`
}

type CallersListResult struct {
	Services []CallersView `json:"services"`
}

// CallersWriteResult is the outcome of every callers write.
type CallersWriteResult struct {
	CallersView
	Changed bool `json:"changed"`
	// MigratedLegacy lists legacy allowed_users tag entries converted into
	// full-access rules; DroppedLegacy those a new rule already named.
	MigratedLegacy []string `json:"migrated_legacy,omitempty"`
	DroppedLegacy  []string `json:"dropped_legacy,omitempty"`
	DaemonRunning  bool     `json:"daemon_running"`
	Message        string   `json:"message,omitempty"`
}

type callersListArguments struct {
	App string `json:"app,omitempty"`
}

type callersSetArguments struct {
	App           string              `json:"app"`
	Rules         []callerpolicy.Rule `json:"rules"`
	MigrateLegacy bool                `json:"migrate_legacy,omitempty"`
}

func callersViewFor(svc registry.Service, now time.Time) CallersView {
	view := CallersView{App: svc.Name, CallerMode: "legacy", Rules: []CallerRuleView{}, MachineNodes: slices.Clone(svc.MachineNodes)}
	if svc.CallerMode == callerpolicy.CallerModeRules {
		view.CallerMode = callerpolicy.CallerModeRules
	}
	if view.MachineNodes == nil {
		view.MachineNodes = []string{}
	}
	for i, rule := range svc.Callers {
		r := CallerRuleView{Ordinal: callerpolicy.RuleOrdinal(i), Rule: rule, State: "active"}
		r.Deadline, _ = rule.Deadline()
		if rule.ExpiredAt(now) {
			r.State = "expired"
		}
		view.Rules = append(view.Rules, r)
	}
	return view
}

// listCallers is shared by `callers list` and the callers_list tool. Without
// an app it lists every HTTP proxy and file service.
func listCallers(regPath string, args callersListArguments) (CallersListResult, error) {
	reg, err := registry.Load(regPath)
	if err != nil {
		return CallersListResult{}, err
	}
	now := callersNowFn()
	out := CallersListResult{Services: []CallersView{}}
	for _, svc := range reg.Services {
		if args.App != "" && svc.Name != args.App || args.App == "" && svc.Type == registry.TypeTCP {
			continue
		}
		out.Services = append(out.Services, callersViewFor(svc, now))
	}
	if args.App != "" && len(out.Services) == 0 {
		return CallersListResult{}, registry.CodedError{Code: "not_found", Message: "service not found: " + args.App, Next: []string{"tslink list"}}
	}
	return out, nil
}

// callersAuthorize runs inside the registry write transaction: a reduced MCP
// role reaches only its own apps, and a routed or public app needs the portal
// owner like every other single-app mutation.
func callersAuthorize(ctx context.Context) func(*registry.Registry, registry.Service) error {
	return func(reg *registry.Registry, svc registry.Service) error {
		if s, ok := mcpscope.FromContext(ctx); ok && !s.Scope.AllowsApp(svc.Name) {
			return mcpscope.Denied{}
		}
		return authorizePortalServiceMutation(ctx, reg, svc)
	}
}

// writeCallers runs one caller-policy change through the capability gate,
// records its audit receipt and builds the shared result.
func writeCallers(ctx context.Context, regPath, app, action string, write func(auth func(*registry.Registry, registry.Service) error) (registry.CallersChange, error), subject func(registry.CallersChange) string) (CallersWriteResult, error) {
	var change registry.CallersChange
	outcome, err := withCapabilityGate([]string{callerpolicy.CapabilityCallers}, func() error {
		var err error
		change, err = write(callersAuthorize(ctx))
		return err
	})
	if err != nil {
		return CallersWriteResult{}, callersErrorHints(app, err)
	}
	now := callersNowFn()
	result := CallersWriteResult{
		CallersView:    callersViewFor(change.Service, now),
		Changed:        change.Changed,
		MigratedLegacy: change.Migrated,
		DroppedLegacy:  change.Dropped,
		DaemonRunning:  !outcome.DaemonNotRunning,
	}
	if !change.Changed {
		result.Message = "Nothing changed; the stored caller policy already matched."
		return result, nil
	}
	if result.DaemonRunning {
		result.Message = fmt.Sprintf("Saved. The running daemon applies %s's caller rules to its next request without restarting the app's node; open connections the rules no longer admit are closed.", app)
		if change.ModeChanged {
			result.Message = fmt.Sprintf("Saved. %s entered or left caller-rules mode, so its node restarts now: every open connection ends and the app is briefly unreachable. Later rule edits apply without a restart.", app)
		}
	} else {
		result.Message = fmt.Sprintf("Saved. TSLink is not running; %s's caller policy applies when the daemon starts (tslink install or tslink serve).", app)
	}
	if len(change.Migrated) > 0 {
		result.Message += " Migrated legacy allowed_users tag entries into full-access rules: " + strings.Join(change.Migrated, ", ") + "."
	}
	if len(change.Migrated)+len(change.Dropped) > 0 && result.DaemonRunning {
		if !change.ModeChanged {
			result.Message += " allowed_users changed too, so this time the app's node restarts and its open connections end."
		}
	}
	var sub string
	if subject != nil {
		sub = subject(change)
	}
	err = mcpaudit.RecordChange(ctx, regPath, mcpaudit.Surface(ctx), mcpLocalActor(), now, mcpaudit.Change{Action: action, App: app, Subject: sub})
	return result, err
}

// callersErrorHints adds next steps to the registry's coded refusals,
// keeping their codes.
func callersErrorHints(app string, err error) error {
	var coded registry.CodedError
	if !errors.As(err, &coded) || len(coded.Next) > 0 {
		return err
	}
	switch coded.Code {
	case registry.CodeInvalidCallerRule:
		coded.Next = []string{"tslink callers add --help", "tslink callers set --help"}
	case registry.CodeCallerRulesLegacyTagConflict:
		coded.Next = []string{"tslink callers set " + app + " --migrate-legacy ...", "tslink access explain " + app}
	case "conflict", "not_found":
		coded.Next = []string{"tslink callers list " + app}
	default:
		return err
	}
	return coded
}

func migratedSubject(change registry.CallersChange) string {
	return strings.Join(change.Migrated, ",")
}

func setCallersContext(ctx context.Context, regPath string, args callersSetArguments) (CallersWriteResult, error) {
	return writeCallers(ctx, regPath, args.App, "callers_set", func(auth func(*registry.Registry, registry.Service) error) (registry.CallersChange, error) {
		return registry.SetCallersContext(ctx, regPath, args.App, args.Rules, args.MigrateLegacy, callersNowFn(), auth)
	}, migratedSubject)
}

func addCallerRuleContext(ctx context.Context, regPath, app string, rule callerpolicy.Rule, migrateLegacy bool) (CallersWriteResult, error) {
	return writeCallers(ctx, regPath, app, "callers_add", func(auth func(*registry.Registry, registry.Service) error) (registry.CallersChange, error) {
		return registry.EditCallersContext(ctx, regPath, app, func(rules []callerpolicy.Rule) []callerpolicy.Rule { return append(rules, rule) }, migrateLegacy, callersNowFn(), auth)
	}, migratedSubject)
}

func clearCallersContext(ctx context.Context, regPath, app string) (CallersWriteResult, error) {
	return writeCallers(ctx, regPath, app, "callers_clear", func(auth func(*registry.Registry, registry.Service) error) (registry.CallersChange, error) {
		return registry.ClearCallersContext(ctx, regPath, app, auth)
	}, nil)
}

func leaveCallerRulesModeContext(ctx context.Context, regPath, app string, ackWiden bool) (CallersWriteResult, error) {
	return writeCallers(ctx, regPath, app, "callers_mode_legacy", func(auth func(*registry.Registry, registry.Service) error) (registry.CallersChange, error) {
		return registry.LeaveRulesModeContext(ctx, regPath, app, ackWiden, auth)
	}, nil)
}

func forgetMachineNodeContext(ctx context.Context, regPath, app, node string, ackWiden bool) (CallersWriteResult, error) {
	return writeCallers(ctx, regPath, app, "callers_forget_node", func(auth func(*registry.Registry, registry.Service) error) (registry.CallersChange, error) {
		return registry.ForgetMachineNodeContext(ctx, regPath, app, node, ackWiden, auth)
	}, func(registry.CallersChange) string { return node })
}

// decodeCallerRules reads a JSON array of rules strictly: an unknown field is
// a typo that must not silently drop a constraint.
func decodeCallerRules(r io.Reader) ([]callerpolicy.Rule, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxCallerRulesFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxCallerRulesFileBytes {
		return nil, registry.CodedError{Code: registry.CodeInvalidCallerRule, Message: "the rules file exceeds 1MiB"}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var rules []callerpolicy.Rule
	if err := dec.Decode(&rules); err != nil {
		return nil, registry.CodedError{Code: registry.CodeInvalidCallerRule, Message: "the rules file must be a JSON array of caller rules: " + err.Error(), Next: []string{"tslink callers set --help"}}
	}
	if dec.More() {
		return nil, registry.CodedError{Code: registry.CodeInvalidCallerRule, Message: "the rules file holds data after the JSON array", Next: []string{"tslink callers set --help"}}
	}
	return rules, nil
}

func formatCallersView(out io.Writer, v CallersView) {
	fmt.Fprintf(out, "%s: caller mode %s, %d rule(s)", v.App, v.CallerMode, len(v.Rules))
	if len(v.MachineNodes) > 0 {
		fmt.Fprintf(out, ", machine nodes %s", strings.Join(v.MachineNodes, ", "))
	}
	fmt.Fprintln(out)
	for _, r := range v.Rules {
		paths := "all paths"
		if len(r.PathPrefixes) > 0 {
			paths = strings.Join(r.PathPrefixes, ",")
		}
		fmt.Fprintf(out, "  #%s %s %s %s", r.Ordinal, r.Principal, strings.Join(r.Methods, ","), paths)
		if r.Upgrade {
			fmt.Fprint(out, " upgrade")
		}
		if r.Rate != "" {
			fmt.Fprintf(out, " rate %s", r.Rate)
		}
		if r.Burst > 0 {
			fmt.Fprintf(out, " burst %d", r.Burst)
		}
		if r.MaxConcurrent > 0 {
			fmt.Fprintf(out, " max-concurrent %d", r.MaxConcurrent)
		}
		if r.Deadline != nil {
			fmt.Fprintf(out, " until %s", r.Deadline.Format(time.RFC3339))
		}
		fmt.Fprintf(out, " [%s]", r.State)
		if r.Note != "" {
			fmt.Fprintf(out, " %q", r.Note)
		}
		fmt.Fprintln(out)
	}
}

func formatCallersWrite(out io.Writer, r CallersWriteResult) {
	formatCallersView(out, r.CallersView)
	if len(r.MigratedLegacy) > 0 {
		fmt.Fprintf(out, "Migrated legacy tag entries: %s\n", strings.Join(r.MigratedLegacy, ", "))
	}
	if len(r.DroppedLegacy) > 0 {
		fmt.Fprintf(out, "Dropped legacy tag entries already named by a rule: %s\n", strings.Join(r.DroppedLegacy, ", "))
	}
	if r.Message != "" {
		fmt.Fprintln(out, r.Message)
	}
}

// callersWriteCommand wraps one write's flag parsing with the shared output.
func callersWriteCommand(command string, run func(cmd *cobra.Command, args []string, regPath string) (CallersWriteResult, error)) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		regPath, err := registryPathFn()
		if err != nil {
			return err
		}
		result, err := run(cmd, args, regPath)
		if err != nil {
			return err
		}
		if jsonOutput(cmd) {
			output.Success(command, result)
		} else {
			formatCallersWrite(cmd.OutOrStdout(), result)
		}
		return nil
	}
}

// callerRuleFromFlags builds the rule of `callers add`.
func callerRuleFromFlags(cmd *cobra.Command) (callerpolicy.Rule, error) {
	flags := cmd.Flags()
	var rule callerpolicy.Rule
	rule.Principal, _ = flags.GetString("principal")
	rule.Methods, _ = flags.GetStringArray("method")
	all, _ := flags.GetBool("all-methods")
	if all {
		if len(rule.Methods) > 0 {
			return rule, output.ErrUsage("--all-methods conflicts with --method")
		}
		rule.Methods, rule.AllMethodsAck = []string{callerpolicy.AllMethods}, true
	}
	if len(rule.Methods) == 0 {
		return rule, output.ErrUsage("pass --method (repeatable) or --all-methods")
	}
	rule.PathPrefixes, _ = flags.GetStringArray("path")
	rule.Upgrade, _ = flags.GetBool("upgrade")
	rule.Rate, _ = flags.GetString("rate")
	rule.Burst, _ = flags.GetInt("burst")
	rule.MaxConcurrent, _ = flags.GetInt("max-concurrent")
	rule.For, _ = flags.GetString("for")
	rule.Note, _ = flags.GetString("note")
	if expires, _ := flags.GetString("expires-at"); expires != "" {
		if rule.For != "" {
			return rule, output.ErrUsage("--for conflicts with --expires-at")
		}
		t, err := time.Parse(time.RFC3339, expires)
		if err != nil {
			return rule, output.ErrUsage("--expires-at must be an RFC3339 time such as 2030-01-02T15:04:05Z")
		}
		t = t.UTC()
		rule.ExpiresAt = &t
	}
	return rule, nil
}

func init() {
	group := &cobra.Command{
		Use:   "callers",
		Short: "Manage which machine callers may reach an app",
		Long: "Manage an app's caller rules. Machine callers (tagged nodes, and nodes a rule or machine_nodes names) are decided only by caller rules: " +
			"one unexpired rule must match principal, method, upgrade and path together. The first rule switches the app to rules mode; " +
			"clearing rules never widens access. Returning to legacy access or forgetting a machine node needs --ack-widen. " +
			"Rule edits apply to the next request without restarting the app's node; the first rule (entering rules mode) and leaving rules mode restart it, ending its open connections.",
		Args: cobra.NoArgs,
		RunE: runCommandGroup,
	}

	list := &cobra.Command{
		Use:   "list [<app>]",
		Short: "Show caller rules, their state and machine nodes",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, a []string) error {
			regPath, err := registryPathFn()
			if err != nil {
				return err
			}
			var args callersListArguments
			if len(a) == 1 {
				args.App = a[0]
			}
			result, err := listCallers(regPath, args)
			if err != nil {
				return err
			}
			if jsonOutput(cmd) {
				output.Success("callers list", result)
				return nil
			}
			if len(result.Services) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No HTTP or file apps registered.")
			}
			for _, v := range result.Services {
				formatCallersView(cmd.OutOrStdout(), v)
			}
			return nil
		},
	}

	set := &cobra.Command{
		Use:   "set <app>",
		Short: "Replace every caller rule of an app with a JSON array",
		Long: "Replace every caller rule of an app with the JSON array in --rules-file (- reads stdin). Each rule: principal (tag:<name> or node:<StableID>), methods, " +
			"optional all_methods_ack, path_prefixes, upgrade, rate, burst, max_concurrent, expires_at or for, note. " +
			"Legacy allowed_users tag entries are refused unless --migrate-legacy turns each into an explicit full-access rule; the output lists them.",
		Example: "  tslink callers set web --rules-file rules.json\n  echo '[{\"principal\":\"tag:ci\",\"methods\":[\"GET\"]}]' | tslink callers set web --rules-file -",
		Args:    cobra.ExactArgs(1),
		RunE: callersWriteCommand("callers set", func(cmd *cobra.Command, a []string, regPath string) (CallersWriteResult, error) {
			file, _ := cmd.Flags().GetString("rules-file")
			if file == "" {
				return CallersWriteResult{}, output.ErrUsage("--rules-file is required (- reads stdin)")
			}
			var r io.Reader = cmd.InOrStdin()
			if file != "-" {
				f, err := os.Open(file)
				if err != nil {
					return CallersWriteResult{}, output.ErrUsage("cannot read --rules-file: " + err.Error())
				}
				defer f.Close()
				r = f
			}
			rules, err := decodeCallerRules(r)
			if err != nil {
				return CallersWriteResult{}, err
			}
			migrate, _ := cmd.Flags().GetBool("migrate-legacy")
			return setCallersContext(cmd.Context(), regPath, callersSetArguments{App: a[0], Rules: rules, MigrateLegacy: migrate})
		}),
	}
	set.Flags().String("rules-file", "", "JSON array of caller rules; - reads stdin")
	set.Flags().Bool("migrate-legacy", false, "Convert legacy allowed_users tag entries into explicit full-access rules")

	add := &cobra.Command{
		Use:   "add <app>",
		Short: "Append one caller rule to an app",
		Example: "  tslink callers add web --principal tag:ci --method GET --path /api/ --rate 20/s --for 4h\n" +
			"  tslink callers add web --principal node:nABC123 --all-methods --upgrade",
		Args: cobra.ExactArgs(1),
		RunE: callersWriteCommand("callers add", func(cmd *cobra.Command, a []string, regPath string) (CallersWriteResult, error) {
			rule, err := callerRuleFromFlags(cmd)
			if err != nil {
				return CallersWriteResult{}, err
			}
			migrate, _ := cmd.Flags().GetBool("migrate-legacy")
			return addCallerRuleContext(cmd.Context(), regPath, a[0], rule, migrate)
		}),
	}
	add.Flags().String("principal", "", "tag:<name> or node:<StableID>")
	add.Flags().StringArray("method", nil, "Allowed HTTP method (repeatable)")
	add.Flags().Bool("all-methods", false, "Allow every method except CONNECT (acknowledges method *)")
	add.Flags().StringArray("path", nil, "Allowed path prefix (repeatable; default every path)")
	add.Flags().Bool("upgrade", false, "Allow connection upgrades such as WebSocket")
	add.Flags().String("rate", "", "Per-node rate limit: <count>/s, /m or /h")
	add.Flags().Int("burst", 0, "Rate limit burst (requires --rate)")
	add.Flags().Int("max-concurrent", 0, "Per-node concurrent request limit")
	add.Flags().String("for", "", "Rule lifetime from now, such as 4h")
	add.Flags().String("expires-at", "", "Absolute RFC3339 rule deadline")
	add.Flags().String("note", "", "Free-text note")
	add.Flags().Bool("migrate-legacy", false, "Convert legacy allowed_users tag entries into explicit full-access rules")

	clearCmd := &cobra.Command{
		Use:   "clear <app>",
		Short: "Remove every caller rule; rules mode and machine nodes stay, so access only narrows",
		Args:  cobra.ExactArgs(1),
		RunE: callersWriteCommand("callers clear", func(cmd *cobra.Command, a []string, regPath string) (CallersWriteResult, error) {
			return clearCallersContext(cmd.Context(), regPath, a[0])
		}),
	}

	mode := &cobra.Command{
		Use:   "mode <app> legacy",
		Short: "Return an app without rules to legacy access (widens; needs --ack-widen)",
		Long:  "Return an app to legacy access, forgetting its machine nodes, which get back any owner or admin role. Rules mode is entered by the first rule, so legacy is the only accepted mode. Clear the rules first.",
		Args:  cobra.ExactArgs(2),
		RunE: callersWriteCommand("callers mode", func(cmd *cobra.Command, a []string, regPath string) (CallersWriteResult, error) {
			if a[1] != "legacy" {
				return CallersWriteResult{}, output.ErrUsage("the only accepted mode is legacy; rules mode starts with the first rule (tslink callers add)")
			}
			ack, _ := cmd.Flags().GetBool("ack-widen")
			return leaveCallerRulesModeContext(cmd.Context(), regPath, a[0], ack)
		}),
	}
	mode.Flags().Bool("ack-widen", false, "Acknowledge that machine nodes regain their owner or admin role")

	forget := &cobra.Command{
		Use:   "forget-node <app> <node:ID>",
		Short: "Return a machine node to the people path (widens; needs --ack-widen)",
		Args:  cobra.ExactArgs(2),
		RunE: callersWriteCommand("callers forget-node", func(cmd *cobra.Command, a []string, regPath string) (CallersWriteResult, error) {
			ack, _ := cmd.Flags().GetBool("ack-widen")
			return forgetMachineNodeContext(cmd.Context(), regPath, a[0], a[1], ack)
		}),
	}
	forget.Flags().Bool("ack-widen", false, "Acknowledge that the node regains its owner or admin role")

	group.AddCommand(list, set, add, clearCmd, mode, forget)
	rootCmd.AddCommand(group)

	callerRuleSchema := objectSchema(map[string]any{
		"principal":       map[string]any{"type": "string", "description": "tag:<name> or node:<StableID>."},
		"methods":         stringArraySchema(),
		"all_methods_ack": map[string]any{"type": "boolean", "description": "Required with methods [\"*\"]."},
		"path_prefixes":   stringArraySchema(),
		"upgrade":         map[string]any{"type": "boolean"},
		"rate":            map[string]any{"type": "string", "description": "<count>/s, /m or /h."},
		"burst":           map[string]any{"type": "integer", "minimum": 0},
		"max_concurrent":  map[string]any{"type": "integer", "minimum": 0},
		"expires_at":      map[string]any{"type": "string", "format": "date-time"},
		"for":             map[string]any{"type": "string", "description": "Lifetime from the write, such as 4h; excludes expires_at."},
		"note":            map[string]any{"type": "string"},
	}, "principal", "methods")
	callersViewProps := func() map[string]any {
		return map[string]any{
			"app":           map[string]any{"type": "string"},
			"caller_mode":   map[string]any{"type": "string", "enum": []string{"rules", "legacy"}},
			"rules":         map[string]any{"type": "array", "items": nestedObjectSchema("Stored rule with ordinal, computed deadline and state active|expired")},
			"machine_nodes": stringArraySchema(),
		}
	}
	writeOutput := callersViewProps()
	writeOutput["changed"] = map[string]any{"type": "boolean"}
	writeOutput["migrated_legacy"] = stringArraySchema()
	writeOutput["dropped_legacy"] = stringArraySchema()
	writeOutput["daemon_running"] = map[string]any{"type": "boolean", "description": "True when a running daemon applies the change: rule edits on the next request without a restart; entering or leaving rules mode restarts the app's node. False means it applies when the daemon starts."}
	writeOutput["message"] = map[string]any{"type": "string"}
	writeOutputSchema := objectSchema(writeOutput, "app", "changed", "caller_mode", "rules", "machine_nodes", "daemon_running")

	mcpToolHints["callers_list"] = mcpHints(true, false, true, false)
	mcpToolHints["callers_set"] = mcpHints(false, true, true, false)
	mcpToolHints["callers_clear"] = mcpHints(false, true, true, false)
	mcpToolDefinitions = append(mcpToolDefinitions,
		mcpToolDefinition{
			Name:        "callers_list",
			Description: "List caller rules (with ordinal, deadline and active|expired state), caller_mode and machine_nodes of every HTTP/file app or one app. Machine callers are decided only by these rules. Reduced roles see only their apps.",
			InputSchema: objectSchema(map[string]any{"app": map[string]any{"type": "string", "description": "One app; omit for every HTTP and file app."}}),
			OutputSchema: objectSchema(map[string]any{
				"services": map[string]any{"type": "array", "items": objectSchema(callersViewProps(), "app", "caller_mode", "rules", "machine_nodes")},
			}, "services"),
		},
		mcpToolDefinition{
			Name: "callers_set",
			Description: "Replace every caller rule of one HTTP/file app (at least one rule; use callers_clear to remove them). The first rule enters rules mode; node: principals are recorded in machine_nodes. " +
				"Legacy allowed_users tag entries are refused (caller_rules_legacy_tag_conflict) unless migrate_legacy converts each into a full-access rule, listed in migrated_legacy. " +
				"Rule edits apply to the next request without restarting the node; the first rule on an app enters rules mode and restarts its node once, ending open connections. A running daemon without the callers capability refuses the write (daemon_upgrade_required). Owner scope only." + mcpPublicOwnerNote,
			InputSchema: objectSchema(map[string]any{
				"app":            map[string]any{"type": "string", "minLength": 1},
				"rules":          map[string]any{"type": "array", "minItems": 1, "items": callerRuleSchema},
				"migrate_legacy": map[string]any{"type": "boolean", "default": false},
			}, "app", "rules"),
			OutputSchema: writeOutputSchema,
		},
		mcpToolDefinition{
			Name:         "callers_clear",
			Description:  "Remove every caller rule of one app. Rules mode and machine_nodes stay, so machine callers are refused until new rules name them: this only narrows access. Owner, or app-operator within its apps. Returning to legacy access needs the owner's CLI.",
			InputSchema:  objectSchema(map[string]any{"app": map[string]any{"type": "string", "minLength": 1}}, "app"),
			OutputSchema: writeOutputSchema,
		},
	)
}
