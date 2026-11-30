package registry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/anydoor7/tslink/internal/atomicfile"
	"github.com/anydoor7/tslink/internal/callerpolicy"
)

// PolicyRevisionFile is the side-file beside registry.json holding the
// highest policy_revision ever issued. A registry whose policy content is all
// cleared drops its policy section (so it can fall back below schema 4), and
// the side-file keeps the next revision from repeating one already issued.
const PolicyRevisionFile = "policy-revision.json"

type policyRevisionState struct {
	PolicyRevision uint64 `json:"policy_revision"`
}

// PolicyRevisionPath is the side-file of the registry at registryPath.
func PolicyRevisionPath(registryPath string) string {
	return filepath.Join(filepath.Dir(registryPath), PolicyRevisionFile)
}

// policyContent is what a policy revision versions: every service's caller
// fields, blocks, route pools and the deny list. People, guests and routes
// are not policy content and never move the revision.
func policyContent(reg *Registry) []byte {
	if reg == nil {
		reg = &Registry{}
	}
	type serviceCallers struct {
		Name         string              `json:"name"`
		Callers      []callerpolicy.Rule `json:"callers,omitempty"`
		CallerMode   string              `json:"caller_mode,omitempty"`
		MachineNodes []string            `json:"machine_nodes,omitempty"`
	}
	content := struct {
		Services []serviceCallers `json:"services,omitempty"`
		Blocks   []Block          `json:"blocks,omitempty"`
		Pools    []RoutePool      `json:"pools,omitempty"`
		Deny     []int            `json:"deny,omitempty"`
	}{Blocks: reg.Blocks}
	for _, svc := range reg.Services {
		if serviceHasCallerFields(svc) {
			content.Services = append(content.Services, serviceCallers{svc.Name, svc.Callers, svc.CallerMode, svc.MachineNodes})
		}
	}
	if reg.Portal != nil && reg.Portal.Gateway != nil {
		content.Pools = reg.Portal.Gateway.Pools
	}
	if reg.Policy != nil {
		content.Deny = reg.Policy.UpstreamDenyPorts
	}
	data, _ := json.Marshal(content)
	return data
}

// hasPolicyContent reports any schema-4 field other than the policy section's
// revision itself.
func hasPolicyContent(reg *Registry) bool {
	if reg.Policy != nil && len(reg.Policy.UpstreamDenyPorts) > 0 {
		return true
	}
	policy := reg.Policy
	reg.Policy = nil
	defer func() { reg.Policy = policy }()
	return hasAgentFields(reg)
}

// stampPolicyRevision is the single place policy_revision rises. save runs it
// under the registry lock for every write: when the policy content differs
// from the file being replaced, the next revision is recorded in the
// side-file first and then in reg, so a revision is never issued twice, even
// after a fallback dropped the policy section or a write failed after the
// side-file was updated. A registry left without policy content drops its
// policy section; the side-file keeps the sequence.
func stampPolicyRevision(path string, reg *Registry) error {
	prior, known, err := priorPolicyRegistry(path)
	if err != nil {
		return err
	}
	if known && bytes.Equal(policyContent(prior), policyContent(reg)) {
		return nil
	}
	issued, err := readPolicyRevision(path)
	if err != nil {
		return err
	}
	for _, r := range []*Registry{prior, reg} {
		if r != nil && r.Policy != nil {
			issued = max(issued, r.Policy.PolicyRevision)
		}
	}
	next := issued + 1
	data, _ := json.Marshal(policyRevisionState{PolicyRevision: next})
	if err := writeRegistryFile(PolicyRevisionPath(path), append(data, '\n')); err != nil {
		return fmt.Errorf("record policy revision: %w", err)
	}
	if !hasPolicyContent(reg) {
		reg.Policy = nil
		return nil
	}
	if reg.Policy == nil {
		reg.Policy = &Policy{}
	}
	reg.Policy.PolicyRevision = next
	return nil
}

// priorPolicyRegistry reads the file save is about to replace. known is
// false when it exists but cannot be decoded: its policy content is unknown,
// so the write is treated as a policy change.
func priorPolicyRegistry(path string) (prior *Registry, known bool, err error) {
	data, err := readRegistryBytes(path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(bytes.TrimSpace(data)) == 0) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	prior, _, err = decodeForRuntime(data)
	if err != nil {
		return nil, false, nil
	}
	return prior, true, nil
}

func readPolicyRevision(registryPath string) (uint64, error) {
	data, err := atomicfile.ReadFile(PolicyRevisionPath(registryPath))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read policy revision: %w", err)
	}
	var state policyRevisionState
	if err := strictJSONDecode(data, &state); err != nil {
		return 0, CodedError{Code: CodeInvalidPolicy, Message: fmt.Sprintf("%s is malformed (%v); policy writes stop until it is repaired", PolicyRevisionFile, err)}
	}
	return state.PolicyRevision, nil
}
