package registry

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/anydoor7/tslink/internal/callerpolicy"
)

// CodeInvalidPolicy refuses any invalid schema-4 registry-wide state:
// blocks, route pools, the policy section, or schema-4 fields under an older
// schema_version. The message names the part.
const (
	CodeInvalidPolicy      = "invalid_policy"
	CodeUpstreamPortDenied = "upstream_port_denied"
)

// Policy holds the registry-wide policy state. PolicyRevision is the one
// monotonic sequence the CLI and daemon share: every write of blocks, pools,
// caller rules or the deny list increments it under the registry lock.
type Policy struct {
	PolicyRevision uint64 `json:"policy_revision"`
	// UpstreamDenyPorts are ports TSLink never dials on any upstream path.
	UpstreamDenyPorts []int `json:"upstream_deny_ports,omitempty"`
}

func policyError(format string, args ...any) error {
	return CodedError{Code: CodeInvalidPolicy, Message: fmt.Sprintf(format, args...)}
}

func validatePolicy(p *Policy) error {
	if p == nil {
		return nil
	}
	if p.PolicyRevision == 0 {
		return policyError("policy.policy_revision must be positive")
	}
	if len(p.UpstreamDenyPorts) > callerpolicy.MaxUpstreamDenyPorts {
		return policyError("at most %d upstream_deny_ports are allowed", callerpolicy.MaxUpstreamDenyPorts)
	}
	seen := map[int]bool{}
	for _, port := range p.UpstreamDenyPorts {
		if port < 1 || port > 65535 || seen[port] {
			return policyError("upstream_deny_ports entry %d is out of range or repeated", port)
		}
		seen[port] = true
	}
	return nil
}

// policyServiceError refuses a service whose upstream dials a denied port.
// It runs at read (isolating that service) and at every write.
func policyServiceError(p *Policy, svc Service) error {
	if p == nil || len(p.UpstreamDenyPorts) == 0 {
		return nil
	}
	port, ok := serviceUpstreamPort(svc)
	if !ok {
		return nil
	}
	for _, denied := range p.UpstreamDenyPorts {
		if port == denied {
			return CodedError{Code: CodeUpstreamPortDenied, Message: fmt.Sprintf("service %q dials port %d, which policy.upstream_deny_ports refuses; change the target first", svc.Name, port)}
		}
	}
	return nil
}

// serviceUpstreamPort is the port a proxy or tcp target dials; health probes
// reuse the target, so they are covered too.
func serviceUpstreamPort(svc Service) (int, bool) {
	switch svc.Type {
	case TypeProxy:
		u, err := url.Parse(svc.Target)
		if err != nil || u.Host == "" {
			return 0, false
		}
		if p := u.Port(); p != "" {
			n, err := strconv.Atoi(p)
			return n, err == nil
		}
		switch strings.ToLower(u.Scheme) {
		case "https":
			return 443, true
		case "http":
			return 80, true
		}
	case TypeTCP:
		_, p, err := net.SplitHostPort(svc.Target)
		if err != nil {
			return 0, false
		}
		n, err := strconv.Atoi(p)
		return n, err == nil
	}
	return 0, false
}
