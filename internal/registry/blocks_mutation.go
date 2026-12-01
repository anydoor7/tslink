package registry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
)

// Codes of the kill-switch and deny-list writes.
const (
	CodeBlockNotFound = "block_not_found"
	CodeInvalidBlock  = "invalid_block"
)

// PolicyChange is the outcome of one blocks or deny-list write.
type PolicyChange struct {
	// Revision is the policy_revision the write issued; zero when nothing
	// changed. The CLI waits for the daemon to apply it.
	Revision uint64
	Changed  bool
	// Block is the block created or removed.
	Block *Block
	// UpstreamDenyPorts is the deny list after the write.
	UpstreamDenyPorts []int
	// Required lists the daemon capabilities the written registry needs.
	Required []string
}

// policyView is what a policy edit sees: the decoded registry (valid services
// only) and every service entry, the isolated ones included as far as they
// decode, in file order.
type policyView struct {
	Registry *Registry
	Services []Service
}

// mutatePolicy writes blocks and the deny list without the typed rewrite of
// services. Every service entry, an isolated one included, is written back
// byte for byte, so narrowing never waits for an unrelated broken entry to be
// repaired (loadForMutation refuses any isolated service). The write is
// serialized with every other mutation by the registry lock.
//
// A block never changes publicity, so the public-mutation guard of a remote
// owner session, whose snapshot needs loadForMutation, is not consulted.
func mutatePolicy(ctx context.Context, path string, edit func(policyView) (bool, error)) (PolicyChange, error) {
	var change PolicyChange
	ctx = context.WithValue(ctx, publicMutationGuardKey{}, PublicMutationGuard(nil))
	err := withLockContext(ctx, path, func() error {
		if err := convergeRegistryFile(path); err != nil {
			return err
		}
		data, err := readRegistryBytes(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		wire := registryWire{SchemaVersion: LegacyRegistrySchemaVersion, Services: []json.RawMessage{}}
		reg, issues := emptyRegistry(), []ServiceIssue(nil)
		if len(bytes.TrimSpace(data)) > 0 {
			reg, issues, err = decodeForRuntime(data)
			if err != nil {
				return registryLoadError(path, err)
			}
			if err := strictJSONDecode(data, &wire); err != nil {
				return registryLoadError(path, err)
			}
		}
		all := allServices(reg, issues)
		changed, err := edit(policyView{Registry: reg, Services: all})
		if err != nil || !changed {
			return err
		}
		if err := stampPolicyRevision(path, reg); err != nil {
			return err
		}
		for i := range reg.Blocks {
			if reg.Blocks[i].Revision == 0 && reg.Policy != nil {
				reg.Blocks[i].Revision = reg.Policy.PolicyRevision
			}
		}
		if err := validatePolicy(reg.Policy); err != nil {
			return err
		}
		if err := validateBlocks(reg.Blocks, reg.Policy); err != nil {
			return err
		}
		for _, svc := range all {
			if err := policyServiceError(reg.Policy, svc); err != nil {
				return err
			}
		}
		full := *reg
		full.Services = all
		wire.Blocks, wire.Policy = reg.Blocks, reg.Policy
		wire.SchemaVersion = minimumSchemaVersion(&full)
		if wire.Services == nil {
			wire.Services = []json.RawMessage{}
		}
		out, err := marshalFn(wire, "", "  ")
		if err != nil {
			return err
		}
		if err := writeRegistryFile(path, append(out, '\n')); err != nil {
			return err
		}
		change.Changed = true
		if reg.Policy != nil {
			change.Revision = reg.Policy.PolicyRevision
			change.UpstreamDenyPorts = slices.Clone(reg.Policy.UpstreamDenyPorts)
		} else {
			change.Revision, err = readPolicyRevision(path)
		}
		change.Required = RequiredCapabilities(&full)
		return err
	})
	return change, err
}

// allServices lists every service entry in file order.
func allServices(reg *Registry, issues []ServiceIssue) []Service {
	all := slices.Clone(reg.Services)
	for _, issue := range issues {
		at := min(issue.Index, len(all))
		all = slices.Insert(all, at, issue.Service)
	}
	return all
}

// BlockRequest is a new isolate or freeze block; the writer assigns its id,
// revision and creation time.
type BlockRequest struct {
	Kind      string
	Principal string
	Scope     BlockScope
	Reason    string
	By        string
	ExpiresAt *time.Time
	Now       time.Time
	// Authorize runs under the registry lock with the current registry.
	Authorize func(*Registry) error
}

// AddBlock records an isolate or freeze block. It is a narrowing write: it
// never reads through loadForMutation, so an isolated service elsewhere in
// the registry cannot stop it.
func AddBlock(ctx context.Context, path string, req BlockRequest) (PolicyChange, error) {
	created := req.Now.UTC()
	block := Block{Kind: req.Kind, Principal: req.Principal, Scope: normalizeBlockScope(req.Scope), Reason: req.Reason, By: req.By, CreatedAt: created, ExpiresAt: req.ExpiresAt}
	if block.ExpiresAt != nil {
		at := block.ExpiresAt.UTC()
		block.ExpiresAt = &at
	}
	change, err := mutatePolicy(ctx, path, func(view policyView) (bool, error) {
		if req.Authorize != nil {
			if err := req.Authorize(view.Registry); err != nil {
				return false, err
			}
		}
		// Expired blocks enforce nothing: drop them so they never fill the
		// table against other apps' stops.
		view.Registry.Blocks = slices.DeleteFunc(view.Registry.Blocks, func(b Block) bool { return !b.Active(created) })
		if len(view.Registry.Blocks) >= callerpolicy.MaxBlocks {
			return false, CodedError{Code: CodeInvalidBlock, Message: fmt.Sprintf("at most %d active blocks are allowed", callerpolicy.MaxBlocks), Next: []string{"tslink blocks list"}}
		}
		for {
			block.ID = newBlockID(created)
			if !slices.ContainsFunc(view.Registry.Blocks, func(b Block) bool { return b.ID == block.ID }) {
				break
			}
		}
		// The revision is assigned by stampPolicyRevision; validate the
		// rest now with a placeholder so a bad request is refused before a
		// revision is issued.
		probe := block
		probe.Revision = 1
		if err := validateBlocks([]Block{probe}, &Policy{PolicyRevision: 1}); err != nil {
			return false, CodedError{Code: CodeInvalidBlock, Message: errorMessage(err)}
		}
		view.Registry.Blocks = append(view.Registry.Blocks, block)
		return true, nil
	})
	if err != nil {
		return PolicyChange{}, err
	}
	block.Revision = change.Revision
	change.Block = &block
	return change, nil
}

// RemoveBlock deletes one block. authorize sees the block under the lock.
func RemoveBlock(ctx context.Context, path, id string, authorize func(*Registry, Block) error) (PolicyChange, error) {
	var removed Block
	change, err := mutatePolicy(ctx, path, func(view policyView) (bool, error) {
		i := slices.IndexFunc(view.Registry.Blocks, func(b Block) bool { return b.ID == id })
		if i < 0 {
			return false, CodedError{Code: CodeBlockNotFound, Message: fmt.Sprintf("no block %q", id), Next: []string{"tslink blocks list"}}
		}
		removed = view.Registry.Blocks[i]
		if authorize != nil {
			if err := authorize(view.Registry, removed); err != nil {
				return false, err
			}
		}
		view.Registry.Blocks = slices.Delete(slices.Clone(view.Registry.Blocks), i, i+1)
		return true, nil
	})
	if err != nil {
		return PolicyChange{}, err
	}
	change.Block = &removed
	return change, nil
}

// SetUpstreamDenyPorts replaces policy.upstream_deny_ports. A port a
// registered proxy or tcp target dials (isolated entries included) is
// refused: change the target first.
func SetUpstreamDenyPorts(ctx context.Context, path string, ports []int, authorize func(*Registry) error) (PolicyChange, error) {
	ports = slices.Clone(ports)
	slices.Sort(ports)
	ports = slices.Compact(ports)
	return mutatePolicy(ctx, path, func(view policyView) (bool, error) {
		if authorize != nil {
			if err := authorize(view.Registry); err != nil {
				return false, err
			}
		}
		var current []int
		if view.Registry.Policy != nil {
			current = view.Registry.Policy.UpstreamDenyPorts
		}
		if slices.Equal(current, ports) {
			return false, nil
		}
		next := &Policy{UpstreamDenyPorts: ports}
		if view.Registry.Policy != nil {
			next.PolicyRevision = view.Registry.Policy.PolicyRevision
		} else {
			next.PolicyRevision = 1 // replaced by stampPolicyRevision
		}
		if err := validatePolicy(next); err != nil {
			return false, err
		}
		for _, svc := range view.Services {
			if err := policyServiceError(next, svc); err != nil {
				return false, err
			}
		}
		if len(ports) == 0 {
			next.UpstreamDenyPorts = nil
		}
		view.Registry.Policy = next
		return true, nil
	})
}

// ReadPolicyRevision reports the highest policy_revision issued for the
// registry at path: the policy section when present, else the side-file.
func ReadPolicyRevision(path string) (uint64, error) {
	return readPolicyRevision(path)
}

// AppliedPolicyRevision is the policy_revision a daemon may publish after
// applying applied. It reads the registry and the revision side-file under
// the registry lock, so no writer is between its side-file and registry
// writes, and answers ok only when the stored policy content is still the
// applied content. A busy lock or newer content answers ok false: the write
// in progress triggers another load.
func AppliedPolicyRevision(path string, applied *Registry) (revision uint64, ok bool, err error) {
	acquired, err := tryWithLock(path, func() error {
		data, err := readRegistryBytes(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		current := emptyRegistry()
		if len(bytes.TrimSpace(data)) > 0 {
			if current, _, err = decodeForRuntime(data); err != nil {
				return err
			}
		}
		if !bytes.Equal(policyContent(current), policyContent(applied)) {
			return nil
		}
		ok = true
		if current.Policy != nil {
			revision = current.Policy.PolicyRevision
			return nil
		}
		revision, err = readPolicyRevision(path)
		return err
	})
	if err != nil || !acquired {
		return 0, false, err
	}
	return revision, ok, nil
}

// removeAppBlocks drops a removed app from block scopes in the same write;
// a block left with no scope goes with it.
func removeAppBlocks(reg *Registry, app string) {
	kept := reg.Blocks[:0:0]
	for _, b := range reg.Blocks {
		if !b.Scope.All && slices.Contains(b.Scope.Apps, app) {
			b.Scope.Apps = slices.DeleteFunc(slices.Clone(b.Scope.Apps), func(a string) bool { return a == app })
			if len(b.Scope.Apps) == 0 && len(b.Scope.Pools) == 0 {
				continue
			}
		}
		kept = append(kept, b)
	}
	if len(kept) == 0 {
		kept = nil
	}
	reg.Blocks = kept
}

func normalizeBlockScope(s BlockScope) BlockScope {
	if s.All {
		return BlockScope{All: true}
	}
	s.Apps = slices.Clone(s.Apps)
	s.Pools = slices.Clone(s.Pools)
	slices.Sort(s.Apps)
	slices.Sort(s.Pools)
	return s
}

func errorMessage(err error) string {
	var coded CodedError
	if errors.As(err, &coded) {
		return coded.Message
	}
	return err.Error()
}

// newBlockID is "b_" and a ULID: a millisecond timestamp and 80 random bits
// in Crockford base32, so ids sort by creation.
func newBlockID(now time.Time) string {
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	var raw [16]byte
	ms := uint64(now.UnixMilli())
	binary.BigEndian.PutUint64(raw[:8], ms<<16)
	_, _ = rand.Read(raw[6:])
	// 128 bits as 26 base32 digits, most significant first.
	hi, lo := binary.BigEndian.Uint64(raw[:8]), binary.BigEndian.Uint64(raw[8:])
	var out [26]byte
	for i := 25; i >= 0; i-- {
		out[i] = alphabet[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return "b_" + string(out[:])
}
