package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/anydoor7/tslink/internal/accesslog"
	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/inspect"
	"github.com/anydoor7/tslink/internal/output"
	"github.com/anydoor7/tslink/internal/registry"
	"github.com/spf13/cobra"
)

const accessIdentityFailureModeDenyWhenUnresolved = "deny_when_identity_unresolved"

// accessExplainJSONData carries an AccessExplainResult into the result
// envelope's data slot. Custom marshaling keeps the wire data flat, so the
// envelope publishes the AccessExplainResult fields directly.
type accessExplainJSONData struct {
	AccessExplain AccessExplainResult
}

func (d accessExplainJSONData) MarshalJSON() ([]byte, error) { return json.Marshal(d.AccessExplain) }

type AccessExplainResult struct {
	Reasons                []accesslog.Count                  `json:"reasons,omitempty"`
	ReasonsUnavailable     bool                               `json:"reasons_unavailable,omitempty"`
	SchemaVersion          int                                `json:"schema_version"`
	Service                string                             `json:"service"`
	Summary                string                             `json:"summary"`
	TSLinkKnown            AccessExplainKnown                 `json:"tslink_known"`
	TSLinkLocalEnforcement AccessExplainLocalEnforcement      `json:"tslink_local_enforcement"`
	ExternalPolicyUnknown  AccessExplainExternalPolicyUnknown `json:"external_policy_unknown"`
	BackendAuthAssumption  AccessExplainBackendAuthAssumption `json:"backend_auth_assumption"`
	// CallerDecision answers a what-if caller query (--caller, --method,
	// --path); absent without one.
	CallerDecision *AccessExplainCallerDecision `json:"caller_decision,omitempty"`
}

type AccessExplainKnown struct {
	PreserveHost                 bool                              `json:"preserve_host"`
	ServiceType                  string                            `json:"service_type"`
	Endpoint                     inspect.EndpointView              `json:"endpoint"`
	Exposure                     inspect.ExposureView              `json:"exposure"`
	Tags                         inspect.SummaryView               `json:"tags"`
	Allow                        inspect.SummaryView               `json:"allow"`
	Backend                      inspect.BackendView               `json:"backend"`
	Warnings                     []inspect.WarningView             `json:"warnings,omitempty"`
	TargetLoopbackClassification AccessExplainTargetClassification `json:"target_loopback_classification"`
}

type AccessExplainTargetClassification struct {
	AppliesTo      string `json:"applies_to"`
	Meaningful     bool   `json:"meaningful"`
	Classification string `json:"classification"`
	Host           string `json:"host,omitempty"`
	Port           string `json:"port,omitempty"`
	Summary        string `json:"summary"`
}

type AccessExplainLocalEnforcement struct {
	Kind           string                      `json:"kind"`
	Applies        bool                        `json:"applies"`
	Summary        string                      `json:"summary"`
	AllowList      inspect.SummaryView         `json:"allow_list"`
	FailureMode    string                      `json:"failure_mode,omitempty"`
	PublicExposure AccessExplainPublicExposure `json:"public_exposure"`
	Notes          []string                    `json:"notes"`
	People         *AccessExplainPeople        `json:"people,omitempty"`
	Callers        *AccessExplainCallers       `json:"callers,omitempty"`
}

// AccessExplainCallers summarizes a service's caller policy; present only
// when the service has caller fields.
type AccessExplainCallers struct {
	Mode         string   `json:"mode"`
	Rules        int      `json:"rules"`
	MachineNodes int      `json:"machine_nodes"`
	Notes        []string `json:"notes"`
}

// AccessExplainCallerDecision is the caller gate's verdict for one
// hypothetical machine or person request, evaluated from the registry now.
// Rule is the admitting rule's ordinal; Reason is empty when the gate admits
// (a person then continues to the people decision).
type AccessExplainCallerDecision struct {
	Machine bool   `json:"machine"`
	Rule    string `json:"rule"`
	Reason  string `json:"reason"`
	Summary string `json:"summary"`
}

// accessExplainArguments is the wire shape of access_explain and the parsed
// form of `tslink access explain`. Caller, Method and Path ask a what-if
// question; all three are required together.
type accessExplainArguments struct {
	Service string `json:"service"`
	Caller  string `json:"caller,omitempty"`
	Method  string `json:"method,omitempty"`
	Path    string `json:"path,omitempty"`
	Upgrade bool   `json:"upgrade,omitempty"`
}

func (a accessExplainArguments) query() bool {
	return a.Caller != "" || a.Method != "" || a.Path != "" || a.Upgrade
}

func (a accessExplainArguments) validate() error {
	if !a.query() {
		return nil
	}
	if a.Caller == "" || a.Method == "" || a.Path == "" {
		return output.ErrUsage("a caller what-if needs --caller, --method and --path together")
	}
	if err := callerpolicy.ValidatePrincipal(a.Caller); err != nil {
		return output.ErrUsage(err.Error())
	}
	return nil
}

var accessCallerNotes = []string{
	"Machine callers (tagged nodes and machine_nodes) are decided only by caller rules; legacy allow entries and owner or admin roles do not apply to them.",
	"One unexpired rule must match principal, method, upgrade and path prefix together; rules never combine.",
	"Clearing or expiring rules never widens access; returning to legacy access needs the owner's --ack-widen.",
	"Request paths are checked for one canonical form; an ambiguous escaped path is refused with 400 path_noncanonical.",
	"Loopback is not an authentication boundary for X-TSLink-* headers; TSLink strips inbound ones on every path.",
}

func accessCallersFor(svc registry.Service) *AccessExplainCallers {
	if len(svc.Callers) == 0 && svc.CallerMode == "" && len(svc.MachineNodes) == 0 {
		return nil
	}
	mode := "legacy"
	if svc.CallerMode == callerpolicy.CallerModeRules {
		mode = callerpolicy.CallerModeRules
	}
	return &AccessExplainCallers{Mode: mode, Rules: len(svc.Callers), MachineNodes: len(svc.MachineNodes), Notes: slices.Clone(accessCallerNotes)}
}

// accessCallerDecision mirrors the daemon's caller gate order for a service
// in rules mode: path form, classification, then one matching rule.
func accessCallerDecision(svc registry.Service, args accessExplainArguments, now time.Time) *AccessExplainCallerDecision {
	caller := callerpolicy.Caller{Tags: []string{args.Caller}}
	if strings.HasPrefix(args.Caller, callerpolicy.NodePrefix) {
		caller = callerpolicy.Caller{NodeID: strings.TrimPrefix(args.Caller, callerpolicy.NodePrefix)}
	}
	policy := callerpolicy.ServicePolicy{Callers: svc.Callers, Mode: svc.CallerMode, MachineNodes: svc.MachineNodes}
	d := &AccessExplainCallerDecision{Machine: callerpolicy.IsMachine(policy, caller)}
	switch {
	case svc.CallerMode != callerpolicy.CallerModeRules:
		d.Summary = "Caller rules do not apply: this service uses legacy access, so allow entries and Tailscale policy decide."
	case args.Method == "CONNECT":
		d.Reason, d.Summary = callerpolicy.ReasonNoGrant, "CONNECT is refused on every path."
	case callerpolicy.CheckPath(args.Path) != nil:
		d.Reason, d.Summary = callerpolicy.ReasonPathNoncanonical, "The path has no single canonical form; the gate answers 400 path_noncanonical."
	case !d.Machine:
		d.Summary = "Not a machine caller: the request continues to the people decision."
	default:
		v := callerpolicy.Evaluate(svc.Callers, caller, callerpolicy.Request{Method: args.Method, Path: args.Path, Upgrade: args.Upgrade}, now)
		if v.Rule >= 0 {
			d.Rule, d.Summary = callerpolicy.RuleOrdinal(v.Rule), "Admitted by caller rule "+callerpolicy.RuleOrdinal(v.Rule)+", subject to its rate and concurrency limits."
		} else {
			d.Reason, d.Summary = v.Reason, "Refused by the caller rules: "+v.Reason+"."
		}
	}
	return d
}

type AccessExplainPeople struct {
	Scoped         bool   `json:"scoped"`
	KnownLogins    int    `json:"known_logins"`
	Grants         int    `json:"grants"`
	Tombstones     int    `json:"tombstones"`
	DetailsCommand string `json:"details_command"`
}

type AccessExplainPublicExposure struct {
	Public  bool   `json:"public"`
	Summary string `json:"summary"`
}

type AccessExplainExternalPolicyUnknown struct {
	Known         bool     `json:"known"`
	Summary       string   `json:"summary"`
	UnknownLayers []string `json:"unknown_layers"`
}

type AccessExplainBackendAuthAssumption struct {
	Proven           bool     `json:"proven"`
	Summary          string   `json:"summary"`
	OutsideTSLink    bool     `json:"outside_tslink"`
	OutOfScopeLayers []string `json:"out_of_scope_layers"`
}

type accessTarget struct {
	Host            string
	Port            string
	LoopbackOrLocal bool
}

// accessExplainResultForPath reads one registry and explains one service.
// `tslink access explain` and the MCP access_explain tool share it, so the
// two surfaces cannot disagree about what TSLink claims to know.
func accessExplainResultForPath(regPath, serviceName string) (AccessExplainResult, error) {
	return accessExplainForArguments(regPath, accessExplainArguments{Service: serviceName})
}

func accessExplainForArguments(regPath string, args accessExplainArguments) (AccessExplainResult, error) {
	if err := args.validate(); err != nil {
		return AccessExplainResult{}, err
	}
	serviceName := args.Service
	reg, err := registry.Load(regPath)
	if err != nil {
		return AccessExplainResult{}, err
	}
	for _, svc := range reg.Services {
		if svc.Name != serviceName {
			continue
		}
		result := buildAccessExplainResult(svc, reg.People...)
		if args.query() {
			result.CallerDecision = accessCallerDecision(svc, args, callersNowFn())
		}
		logs, err := accesslog.Query(filepath.Dir(regPath), accesslog.Filter{App: svc.Name, Limit: 1})
		result.ReasonsUnavailable = err != nil
		if err == nil {
			result.Reasons = logs.Summary.Reasons
		}
		return result, nil
	}
	return AccessExplainResult{}, output.ErrNotFound(fmt.Sprintf("service not found: %s", serviceName))
}

func runAccessExplain(serviceName string, out io.Writer, isJSON bool) error {
	return runAccessExplainArguments(accessExplainArguments{Service: serviceName}, out, isJSON)
}

func runAccessExplainArguments(args accessExplainArguments, out io.Writer, isJSON bool) error {
	regPath, err := registryPathFn()
	if err != nil {
		return err
	}
	result, err := accessExplainForArguments(regPath, args)
	if err != nil {
		return err
	}
	if isJSON {
		output.WriteJSON(out, output.NewSuccess("access explain", accessExplainJSONData{AccessExplain: result}))
		return nil
	}
	formatAccessExplain(result, out)
	return nil
}

func buildAccessExplainResult(svc registry.Service, people ...registry.Person) AccessExplainResult {
	view := inspect.ServiceViewFor(svc)
	view.Backend = accessSafeBackendView(view.Backend)

	known := AccessExplainKnown{
		ServiceType:                  view.Type,
		PreserveHost:                 view.PreserveHost,
		Endpoint:                     view.Endpoint,
		Exposure:                     view.Exposure,
		Tags:                         view.Tags,
		Allow:                        view.Allow,
		Backend:                      view.Backend,
		Warnings:                     append([]inspect.WarningView(nil), view.Warnings...),
		TargetLoopbackClassification: accessTargetClassificationFor(svc),
	}
	enforcement := accessLocalEnforcementFor(svc, view)
	if registry.PeopleServiceSupported(svc) && (svc.PeopleScoped || len(people) > 0) {
		details := &AccessExplainPeople{Scoped: svc.PeopleScoped, KnownLogins: len(people), DetailsCommand: "tslink people list --json"}
		for _, p := range people {
			if p.Revoked {
				details.Tombstones++
			}
			for _, g := range p.Grants {
				if g.App == svc.Name {
					details.Grants++
				}
			}
		}
		enforcement.Kind, enforcement.Applies = "http_people", true
		enforcement.People = details
		enforcement.FailureMode = accessIdentityFailureModeDenyWhenUnresolved
		enforcement.Summary = "TSLink checks people grants, expiry and revocation tombstones on each HTTP request. Known untagged logins override legacy allow rules; inspect tslink people list --json."
		enforcement.Notes = []string{
			"Known untagged people need an active app grant even on unscoped apps; revoked, expired and unassigned logins are denied.",
			"On people-scoped apps, unknown callers require an explicit legacy allow rule; an empty legacy list denies them. Tagged machines cannot use person grants.",
			"On unscoped apps, other callers retain legacy rules. Identity failures deny; principals remain redacted here. See tslink people list --json for detailed local policy.",
		}
		if svc.PeopleScoped {
			enforcement.AllowList.Mode = "people_scoped"
		} else {
			enforcement.AllowList.Mode = "people_override"
		}
		known.Allow = enforcement.AllowList
	}
	enforcement.Callers = accessCallersFor(svc)
	externalUnknown := accessExternalPolicyUnknown(view)
	backendAuth := accessBackendAuthAssumption()

	result := AccessExplainResult{
		SchemaVersion:          inspect.SchemaVersion,
		Service:                svc.Name,
		TSLinkKnown:            known,
		TSLinkLocalEnforcement: enforcement,
		ExternalPolicyUnknown:  externalUnknown,
		BackendAuthAssumption:  backendAuth,
	}
	result.Summary = accessExplainSummary(result)
	return result
}

func accessLocalEnforcementFor(svc registry.Service, view inspect.ServiceView) AccessExplainLocalEnforcement {
	publicExposure := accessPublicExposureFor(view)
	allow := view.Allow
	var enforcement AccessExplainLocalEnforcement
	switch svc.Type {
	case registry.TypeTCP:
		enforcement = AccessExplainLocalEnforcement{
			Kind:           "tcp_no_http_enforcement",
			Applies:        false,
			Summary:        "Raw TCP services do not receive TSLink HTTP identity or allow-list enforcement; TSLink provides a raw private route only.",
			AllowList:      allow,
			PublicExposure: publicExposure,
			Notes: []string{
				"TSLink cannot evaluate or enforce HTTP principals on raw TCP streams.",
				"Tailscale or Headscale policy and backend authentication still determine real access.",
			},
		}
	case registry.TypeProxy, registry.TypeFile:
		if len(svc.AllowedUsers) > 0 {
			enforcement = AccessExplainLocalEnforcement{
				Kind:           "http_allow_list",
				Applies:        true,
				Summary:        fmt.Sprintf("TSLink HTTP allow-list enforcement applies to %d redacted principal(s).", len(svc.AllowedUsers)),
				AllowList:      allow,
				FailureMode:    accessIdentityFailureModeDenyWhenUnresolved,
				PublicExposure: publicExposure,
				Notes: []string{
					"Allowed principals are intentionally redacted.",
					"Requests are denied when Tailscale identity cannot be resolved.",
				},
			}
		} else {
			enforcement = AccessExplainLocalEnforcement{
				Kind:           "no_local_allow_list",
				Applies:        false,
				Summary:        "No TSLink local user allow-list is configured for this HTTP service.",
				AllowList:      allow,
				PublicExposure: publicExposure,
				Notes: []string{
					"Tailnet policy, sharing, tag ownership, Funnel policy, and backend authentication still matter.",
				},
			}
		}
	default:
		enforcement = AccessExplainLocalEnforcement{
			Kind:           "unknown_service_type",
			Applies:        false,
			Summary:        "TSLink local enforcement cannot be classified for this unknown service type.",
			AllowList:      allow,
			PublicExposure: publicExposure,
			Notes: []string{
				"Review the registry entry with a TSLink version that understands this service type.",
			},
		}
	}
	return accessAddContextNotes(enforcement, svc, view)
}

func accessAddContextNotes(enforcement AccessExplainLocalEnforcement, svc registry.Service, view inspect.ServiceView) AccessExplainLocalEnforcement {
	if svc.Type == registry.TypeTCP && svc.Funnel {
		enforcement.Notes = append(enforcement.Notes, "Tailscale Funnel does not carry raw TCP; a hand-edited TCP Funnel registry mark is not proof of public reachability.")
	}
	return enforcement
}

func accessPublicExposureFor(view inspect.ServiceView) AccessExplainPublicExposure {
	if view.Exposure.Public {
		return AccessExplainPublicExposure{
			Public:  true,
			Summary: "Public exposure is configured via Tailscale Funnel; TSLink makes no private tailnet-only claim for this service.",
		}
	}
	return AccessExplainPublicExposure{
		Public:  false,
		Summary: "TSLink registry does not mark this service as public, but this command does not evaluate remote tailnet policy.",
	}
}

func accessExternalPolicyUnknown(view inspect.ServiceView) AccessExplainExternalPolicyUnknown {
	unknown := AccessExplainExternalPolicyUnknown{
		Known:   false,
		Summary: "This command reads the local TSLink registry only; it does not evaluate live Tailscale or Headscale policy.",
		UnknownLayers: []string{
			"Tailscale/Headscale membership",
			"Tailscale ACL/grants",
			"device sharing",
			"tag ownership",
			"Funnel policy",
		},
	}
	return unknown
}

func accessBackendAuthAssumption() AccessExplainBackendAuthAssumption {
	return AccessExplainBackendAuthAssumption{
		Proven:        false,
		Summary:       "Backend application, database, and SSH authentication are outside TSLink and are not proven by this command.",
		OutsideTSLink: true,
		OutOfScopeLayers: []string{
			"backend application authentication",
			"database authentication",
			"SSH authentication",
		},
	}
}

func accessExplainSummary(result AccessExplainResult) string {
	if result.TSLinkLocalEnforcement.PublicExposure.Public {
		return fmt.Sprintf(
			"TSLink knows service %q as a %s service with public Funnel exposure; external policy and backend authentication are not evaluated.",
			result.Service,
			result.TSLinkKnown.ServiceType,
		)
	}
	switch result.TSLinkLocalEnforcement.Kind {
	case "http_people":
		return fmt.Sprintf("TSLink knows service %q with local people grant, expiry and tombstone enforcement; see tslink people list --json. External policy and backend authentication are not evaluated.", result.Service)
	case "http_allow_list":
		return fmt.Sprintf(
			"TSLink knows service %q as a %s service with local HTTP allow-list enforcement for %d redacted principal(s); external policy and backend authentication are not evaluated.",
			result.Service,
			result.TSLinkKnown.ServiceType,
			result.TSLinkLocalEnforcement.AllowList.Count,
		)
	case "tcp_no_http_enforcement":
		return fmt.Sprintf(
			"TSLink knows service %q as a raw TCP service; TSLink HTTP identity and allow-list enforcement do not apply, and external policy plus backend authentication are not evaluated.",
			result.Service,
		)
	case "no_local_allow_list":
		return fmt.Sprintf(
			"TSLink knows service %q as a %s service with no local TSLink user allow-list; external policy and backend authentication are not evaluated.",
			result.Service,
			result.TSLinkKnown.ServiceType,
		)
	default:
		return fmt.Sprintf(
			"TSLink knows service %q locally, but this command does not evaluate external policy or backend authentication.",
			result.Service,
		)
	}
}

func accessTargetClassificationFor(svc registry.Service) AccessExplainTargetClassification {
	switch svc.Type {
	case registry.TypeProxy:
		target, err := accessClassifyProxyTarget(svc.Target)
		return accessNetworkTargetClassification("network_target", target, err)
	case registry.TypeTCP:
		target, err := accessClassifyHostPortTarget(svc.Target, "")
		return accessNetworkTargetClassification("network_target", target, err)
	case registry.TypeFile:
		return AccessExplainTargetClassification{
			AppliesTo:      "filesystem_path",
			Meaningful:     false,
			Classification: "not_applicable",
			Summary:        "File services expose a local filesystem path; network loopback classification is not applicable.",
		}
	default:
		return AccessExplainTargetClassification{
			AppliesTo:      "unknown",
			Meaningful:     false,
			Classification: "unsupported_service_type",
			Summary:        "Target loopback classification is unavailable for this service type.",
		}
	}
}

func accessNetworkTargetClassification(appliesTo string, target accessTarget, err error) AccessExplainTargetClassification {
	if err != nil {
		return AccessExplainTargetClassification{
			AppliesTo:      appliesTo,
			Meaningful:     true,
			Classification: "unknown",
			Summary:        "Target host and port could not be parsed for loopback classification.",
		}
	}
	classification := "non_loopback"
	summary := "Target host is not loopback/local."
	if target.LoopbackOrLocal {
		classification = "loopback_or_local"
		summary = "Target host is loopback/local."
	}
	return AccessExplainTargetClassification{
		AppliesTo:      appliesTo,
		Meaningful:     true,
		Classification: classification,
		Host:           target.Host,
		Port:           target.Port,
		Summary:        summary,
	}
}

func accessClassifyProxyTarget(raw string) (accessTarget, error) {
	if raw == "" {
		return accessTarget{}, fmt.Errorf("empty proxy target")
	}
	if !strings.Contains(raw, "://") {
		return accessClassifyHostPortTarget(accessRedactSchemelessTargetDisplay(raw), "80")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return accessTarget{}, err
	}
	if parsed.Host == "" {
		return accessTarget{}, fmt.Errorf("proxy target host is empty")
	}
	defaultPort := "80"
	if strings.EqualFold(parsed.Scheme, "https") {
		defaultPort = "443"
	}
	return accessClassifyHostPortTarget(parsed.Host, defaultPort)
}

func accessClassifyHostPortTarget(authority, defaultPort string) (accessTarget, error) {
	host, port, err := net.SplitHostPort(authority)
	if err != nil {
		if defaultPort == "" {
			return accessTarget{}, err
		}
		if accessAuthorityHasExplicitPort(authority) {
			return accessTarget{}, err
		}
		host = strings.Trim(authority, "[]")
		port = defaultPort
	}
	if port == "" {
		return accessTarget{}, fmt.Errorf("missing target port")
	}
	parsedPort, err := strconv.Atoi(port)
	if err != nil || parsedPort <= 0 || parsedPort > 65535 {
		return accessTarget{}, fmt.Errorf("invalid target port %q", port)
	}
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	return accessTarget{
		Host:            host,
		Port:            port,
		LoopbackOrLocal: accessIsLoopbackOrLocalHost(host),
	}, nil
}

func accessAuthorityHasExplicitPort(authority string) bool {
	if strings.HasPrefix(authority, "[") {
		return strings.Contains(authority, "]:")
	}
	return strings.Count(authority, ":") == 1
}

func accessIsLoopbackOrLocalHost(host string) bool {
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	if host == "" || strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

func accessSafeBackendView(view inspect.BackendView) inspect.BackendView {
	view.Display = inspect.SanitizeBackendDisplay(view.Display)
	return view
}

func accessRedactSchemelessTargetDisplay(raw string) string {
	display := raw
	if cut := strings.IndexAny(display, "?#"); cut >= 0 {
		display = display[:cut]
	}

	prefix := ""
	rest := display
	if schemeIndex := strings.Index(rest, "://"); schemeIndex >= 0 {
		prefix = rest[:schemeIndex+len("://")]
		rest = rest[schemeIndex+len("://"):]
	}
	return prefix + accessRedactSchemelessUserinfo(rest)
}

func accessRedactSchemelessUserinfo(raw string) string {
	if raw == "" || strings.HasPrefix(raw, "/") {
		return raw
	}
	authorityEnd := strings.Index(raw, "/")
	if authorityEnd < 0 {
		authorityEnd = len(raw)
	}
	authority := raw[:authorityEnd]
	if userinfoEnd := strings.LastIndex(authority, "@"); userinfoEnd >= 0 {
		return raw[userinfoEnd+1:]
	}
	return raw
}

func formatAccessExplain(result AccessExplainResult, out io.Writer) {
	known := result.TSLinkKnown
	enforcement := result.TSLinkLocalEnforcement

	fmt.Fprintf(out, "TSLink access explain: %s\n", result.Service)
	fmt.Fprintf(out, "Summary: %s\n\n", result.Summary)

	fmt.Fprintln(out, "TSLink knows:")
	fmt.Fprintf(out, "  Type: %s\n", known.ServiceType)
	fmt.Fprintf(out, "  Endpoint: %s (%s)\n", emptyDash(known.Endpoint.Display), emptyDash(known.Endpoint.Kind))
	fmt.Fprintf(out, "  Exposure: %s, public=%t\n", emptyDash(known.Exposure.Kind), known.Exposure.Public)
	fmt.Fprintf(out, "  Tags: %s\n", summaryLabel(known.Tags))
	fmt.Fprintf(out, "  Allow: %s\n", summaryLabel(known.Allow))
	if known.ServiceType == registry.TypeProxy {
		fmt.Fprintf(out, "  Use canonical external Host: %t\n", known.PreserveHost)
	}
	fmt.Fprintf(out, "  Backend: %s (%s)\n", emptyDash(known.Backend.Display), emptyDash(known.Backend.Kind))
	fmt.Fprintf(out, "  Target classification: %s - %s\n", known.TargetLoopbackClassification.Classification, known.TargetLoopbackClassification.Summary)
	if len(known.Warnings) > 0 {
		fmt.Fprintln(out, "  Warnings:")
		for _, warning := range known.Warnings {
			fmt.Fprintf(out, "    %s: %s\n", warning.Code, warning.Message)
		}
	}
	fmt.Fprintln(out)

	fmt.Fprintln(out, "TSLink local enforcement:")
	fmt.Fprintf(out, "  %s\n", enforcement.Summary)
	fmt.Fprintf(out, "  Allow-list summary: %s\n", summaryLabel(enforcement.AllowList))
	if enforcement.FailureMode != "" {
		fmt.Fprintf(out, "  Failure mode: %s\n", enforcement.FailureMode)
	}
	fmt.Fprintf(out, "  Public exposure: %t - %s\n", enforcement.PublicExposure.Public, enforcement.PublicExposure.Summary)
	for _, note := range enforcement.Notes {
		fmt.Fprintf(out, "  Note: %s\n", note)
	}
	if c := enforcement.Callers; c != nil {
		fmt.Fprintf(out, "  Caller policy: mode %s, %d rule(s), %d machine node(s)\n", c.Mode, c.Rules, c.MachineNodes)
		for _, note := range c.Notes {
			fmt.Fprintf(out, "    Note: %s\n", note)
		}
	}
	if d := result.CallerDecision; d != nil {
		fmt.Fprintf(out, "  Caller decision: machine=%t rule=%s reason=%s - %s\n", d.Machine, emptyDash(d.Rule), emptyDash(d.Reason), d.Summary)
	}

	fmt.Fprintln(out, "\nExternal policy unknown:")
	fmt.Fprintf(out, "  known: %t\n", result.ExternalPolicyUnknown.Known)
	fmt.Fprintf(out, "  %s\n", result.ExternalPolicyUnknown.Summary)
	fmt.Fprintf(out, "  Unknown layers: %s\n", strings.Join(result.ExternalPolicyUnknown.UnknownLayers, ", "))

	fmt.Fprintln(out, "\nBackend auth assumption:")
	fmt.Fprintf(out, "  proven: %t\n", result.BackendAuthAssumption.Proven)
	fmt.Fprintf(out, "  %s\n", result.BackendAuthAssumption.Summary)
	fmt.Fprintf(out, "  Out-of-scope layers: %s\n", strings.Join(result.BackendAuthAssumption.OutOfScopeLayers, ", "))
}

var accessCmd = &cobra.Command{
	Use:   "access",
	Short: "Explain local access knowledge for registered services",
	Long: `Explain what TSLink can and cannot know about registered service access.

These commands read the local TSLink registry. They do not evaluate live
Tailscale or Headscale membership, ACL/grants, sharing, tag ownership, Funnel
policy, or backend application authentication.`,
	Args: cobra.NoArgs,
	RunE: runCommandGroup,
}

var accessExplainCmd = &cobra.Command{
	Use:   "explain <service>",
	Short: "Explain local access knowledge for one service",
	Long: `Explain what TSLink knows locally about one registered service and what
remains outside this command.

The explanation is registry-local. It does not prove live Tailscale or
Headscale policy, sharing, tag ownership, Funnel reachability, or backend
application/database/SSH authentication.`,
	Example: "  tslink access explain web\n  tslink access explain web --caller tag:ci --method GET --path /api/items",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		flags := cmd.Flags()
		a := accessExplainArguments{Service: args[0]}
		a.Caller, _ = flags.GetString("caller")
		a.Method, _ = flags.GetString("method")
		a.Path, _ = flags.GetString("path")
		a.Upgrade, _ = flags.GetBool("upgrade")
		return runAccessExplainArguments(a, cmd.OutOrStdout(), jsonOutput(cmd))
	},
}

func init() {
	accessExplainCmd.Flags().String("caller", "", "What-if caller: tag:<name> or node:<StableID>")
	accessExplainCmd.Flags().String("method", "", "What-if HTTP method (with --caller)")
	accessExplainCmd.Flags().String("path", "", "What-if escaped request path (with --caller)")
	accessExplainCmd.Flags().Bool("upgrade", false, "What-if connection upgrade (with --caller)")
	accessCmd.AddCommand(accessExplainCmd)
	rootCmd.AddCommand(accessCmd)
}
