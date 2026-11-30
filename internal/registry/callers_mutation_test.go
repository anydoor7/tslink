package registry

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
)

func callersRegistry(t *testing.T, svcs ...Service) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "registry.json")
	for _, svc := range svcs {
		if svc.Target == "" && svc.Type == TypeProxy {
			svc.Target = "http://127.0.0.1:3000"
		}
		if _, err := Add(path, svc); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func revisionOf(t *testing.T, path string) (registryRev, sideRev uint64) {
	t.Helper()
	reg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if reg.Policy != nil {
		registryRev = reg.Policy.PolicyRevision
	}
	sideRev, err = readPolicyRevision(path)
	if err != nil {
		t.Fatal(err)
	}
	return registryRev, sideRev
}

func TestPolicyRevisionRisesOnEveryPolicyWriteAndNeverRepeats(t *testing.T) {
	ctx := context.Background()
	path := callersRegistry(t, Service{Name: "docs", Type: TypeProxy})
	rule := callerpolicy.Rule{Principal: "tag:agent", Methods: []string{"GET"}}
	if _, err := SetCallersContext(ctx, path, "docs", []callerpolicy.Rule{rule}, false, agentT0, nil); err != nil {
		t.Fatal(err)
	}
	if r, s := revisionOf(t, path); r != 1 || s != 1 {
		t.Fatalf("first policy write: registry %d side-file %d, want 1/1", r, s)
	}
	// A write that changes no policy content keeps the revision.
	if _, err := SetCallersContext(ctx, path, "docs", []callerpolicy.Rule{rule}, false, agentT0, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := MutateService(path, "docs", func(svc Service) (Service, error) { svc.Tags = []string{"tag:web"}; return svc, nil }); err != nil {
		t.Fatal(err)
	}
	if r, _ := revisionOf(t, path); r != 1 {
		t.Fatalf("non-policy writes moved the revision to %d", r)
	}
	if _, err := ClearCallersContext(ctx, path, "docs", nil); err != nil {
		t.Fatal(err)
	}
	if r, _ := revisionOf(t, path); r != 2 {
		t.Fatalf("clear: revision %d, want 2", r)
	}
	// Leaving rules mode removes every schema-4 field: the policy section is
	// dropped so the file falls back, and the side-file keeps the sequence.
	if _, err := LeaveRulesModeContext(ctx, path, "docs", true, nil); err != nil {
		t.Fatal(err)
	}
	reg, _ := Load(path)
	if reg.SchemaVersion == AgentRegistrySchemaVersion || reg.Policy != nil {
		t.Fatalf("fallback kept schema 4: schema %d policy %+v", reg.SchemaVersion, reg.Policy)
	}
	if _, s := revisionOf(t, path); s != 3 {
		t.Fatalf("side-file after fallback = %d, want 3", s)
	}
	if _, err := SetCallersContext(ctx, path, "docs", []callerpolicy.Rule{rule}, false, agentT0, nil); err != nil {
		t.Fatal(err)
	}
	if r, s := revisionOf(t, path); r != 4 || s != 4 {
		t.Fatalf("after fallback the revision restarted: registry %d side-file %d, want 4/4", r, s)
	}
	// Removing the service is a policy write too.
	if _, err := Remove(path, "docs"); err != nil {
		t.Fatal(err)
	}
	if _, s := revisionOf(t, path); s != 5 {
		t.Fatalf("remove: side-file %d, want 5", s)
	}
}

func TestPolicyRevisionSideFileAheadOfRegistryWins(t *testing.T) {
	path := callersRegistry(t, Service{Name: "docs", Type: TypeProxy})
	// A write that failed after recording its revision leaves the side-file
	// ahead; the next write must not reissue that number.
	if err := os.WriteFile(PolicyRevisionPath(path), []byte(`{"policy_revision":41}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SetCallersContext(context.Background(), path, "docs", []callerpolicy.Rule{{Principal: "tag:a", Methods: []string{"GET"}}}, false, agentT0, nil); err != nil {
		t.Fatal(err)
	}
	if r, s := revisionOf(t, path); r != 42 || s != 42 {
		t.Fatalf("revision %d/%d, want 42/42", r, s)
	}
	if err := os.WriteFile(PolicyRevisionPath(path), []byte(`not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ClearCallersContext(context.Background(), path, "docs", nil); codeOf(err) != CodeInvalidPolicy {
		t.Fatalf("malformed side-file: %v, want invalid_policy", err)
	}
}

func TestSetCallersRecordsMachineNodesAndAnchorsLifetimes(t *testing.T) {
	path := callersRegistry(t, Service{Name: "docs", Type: TypeProxy})
	rules := []callerpolicy.Rule{
		{Principal: "node:nOWNER", Methods: []string{"GET"}, For: "4h"},
		{Principal: "tag:agent", Methods: []string{"GET"}},
	}
	change, err := SetCallersContext(context.Background(), path, "docs", rules, false, agentT0, nil)
	if err != nil || !change.Changed {
		t.Fatalf("set: %+v %v", change, err)
	}
	if !change.ModeChanged {
		t.Fatal("the first rule did not report entering rules mode")
	}
	svc := change.Service
	if svc.CallerMode != callerpolicy.CallerModeRules || !slices.Equal(svc.MachineNodes, []string{"node:nOWNER"}) {
		t.Fatalf("mode %q nodes %v", svc.CallerMode, svc.MachineNodes)
	}
	if svc.Callers[0].IssuedAt == nil || !svc.Callers[0].IssuedAt.Equal(agentT0) {
		t.Fatalf("for not anchored at write: %v", svc.Callers[0].IssuedAt)
	}
	// Replacing rules never forgets a machine node.
	change, err = SetCallersContext(context.Background(), path, "docs", rules[1:], false, agentT0, nil)
	if err != nil || !slices.Equal(change.Service.MachineNodes, []string{"node:nOWNER"}) {
		t.Fatalf("replace forgot a machine node: %v %v", change.Service.MachineNodes, err)
	}
	if change.ModeChanged {
		t.Fatal("a rule edit inside rules mode reported a mode change")
	}
	if _, err := ForgetMachineNodeContext(context.Background(), path, "docs", "node:nOWNER", false, nil); codeOf(err) != CodeAckWidenRequired {
		t.Fatalf("forget without ack: %v", err)
	}
	if _, err := ForgetMachineNodeContext(context.Background(), path, "docs", "node:nOWNER", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := LeaveRulesModeContext(context.Background(), path, "docs", true, nil); codeOf(err) != "conflict" {
		t.Fatalf("leaving rules mode with rules present: %v", err)
	}
	if _, err := LeaveRulesModeContext(context.Background(), path, "docs", false, nil); codeOf(err) != CodeAckWidenRequired {
		t.Fatalf("leaving rules mode without ack: %v", err)
	}
	if _, err := SetCallersContext(context.Background(), path, "docs", nil, false, agentT0, nil); codeOf(err) != CodeInvalidCallerRule {
		t.Fatalf("empty set: %v", err)
	}
	if _, err := SetCallersContext(context.Background(), path, "nope", rules, false, agentT0, nil); codeOf(err) != "not_found" {
		t.Fatalf("unknown app: %v", err)
	}
}

func TestSetCallersLegacyTagConflictAndMigration(t *testing.T) {
	ctx := context.Background()
	rule := []callerpolicy.Rule{{Principal: "tag:ci", Methods: []string{"GET"}}}

	path := callersRegistry(t, Service{Name: "docs", Type: TypeProxy, AllowedUsers: []string{"alice@example.com", "tag:ci", "tag:deploy"}})
	before, _ := os.ReadFile(path)
	if _, err := SetCallersContext(ctx, path, "docs", rule, false, agentT0, nil); codeOf(err) != CodeCallerRulesLegacyTagConflict {
		t.Fatalf("conflict not refused: %v", err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("a refused set changed the registry")
	}
	change, err := SetCallersContext(ctx, path, "docs", rule, true, agentT0, nil)
	if err != nil {
		t.Fatal(err)
	}
	// tag:ci is already named by the new rule: dropped, never widened to a
	// full-access rule. tag:deploy keeps its legacy full access explicitly.
	if !slices.Equal(change.Dropped, []string{"tag:ci"}) || !slices.Equal(change.Migrated, []string{"tag:deploy"}) {
		t.Fatalf("dropped %v migrated %v", change.Dropped, change.Migrated)
	}
	svc := change.Service
	if !slices.Equal(svc.AllowedUsers, []string{"alice@example.com"}) || len(svc.Callers) != 2 {
		t.Fatalf("allowed %v callers %+v", svc.AllowedUsers, svc.Callers)
	}
	full := svc.Callers[1]
	if full.Principal != "tag:deploy" || full.Methods[0] != "*" || !full.AllMethodsAck || !full.Upgrade {
		t.Fatalf("migrated rule %+v", full)
	}
	// Rules mode now refuses a legacy tag allow through add.
	if _, err := AddWithOptions(path, Service{Name: "docs", Type: TypeProxy, Target: "http://127.0.0.1:3000", AllowedUsers: []string{"tag:new"}}, AddOptions{PreserveUnspecified: true}); codeOf(err) != CodeCallerRulesLegacyTagConflict {
		t.Fatalf("add --allow tag on rules mode: %v", err)
	}

	// Only tags in a legacy list: removing them would admit every person.
	only := callersRegistry(t, Service{Name: "api", Type: TypeProxy, AllowedUsers: []string{"tag:ci"}})
	if _, err := SetCallersContext(ctx, only, "api", []callerpolicy.Rule{{Principal: "tag:other", Methods: []string{"GET"}}}, true, agentT0, nil); codeOf(err) != CodeCallerRulesLegacyTagConflict {
		t.Fatalf("migration that opens the app to people: %v", err)
	}
}

func TestReplacingAddKeepsCallerPolicy(t *testing.T) {
	path := callersRegistry(t, Service{Name: "docs", Type: TypeProxy})
	if _, err := SetCallersContext(context.Background(), path, "docs", []callerpolicy.Rule{{Principal: "node:nX", Methods: []string{"GET"}}}, false, agentT0, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := Add(path, Service{Name: "docs", Type: TypeProxy, Target: "http://127.0.0.1:4000"}); err != nil {
		t.Fatal(err)
	}
	reg, _ := Load(path)
	svc := reg.Services[0]
	if svc.Target != "http://127.0.0.1:4000" || svc.CallerMode != callerpolicy.CallerModeRules || len(svc.Callers) != 1 || len(svc.MachineNodes) != 1 {
		t.Fatalf("re-running add dropped caller policy: %+v", svc)
	}
}

func TestTryExpireCallerRulesLatchesOnlyPassedDeadlines(t *testing.T) {
	path := callersRegistry(t, Service{Name: "docs", Type: TypeProxy})
	soon, later := agentT0.Add(time.Minute), agentT0.Add(time.Hour)
	rules := []callerpolicy.Rule{
		{Principal: "tag:a", Methods: []string{"GET"}, ExpiresAt: &soon},
		{Principal: "tag:b", Methods: []string{"GET"}, ExpiresAt: &later},
	}
	if _, err := SetCallersContext(context.Background(), path, "docs", rules, false, agentT0, nil); err != nil {
		t.Fatal(err)
	}
	if changed, err := TryExpireCallerRules(path, agentT0); err != nil || changed {
		t.Fatalf("nothing due: %v %v", changed, err)
	}
	r0, _ := revisionOf(t, path)
	if changed, err := TryExpireCallerRules(path, soon); err != nil || !changed {
		t.Fatalf("due latch: %v %v", changed, err)
	}
	reg, _ := Load(path)
	if !reg.Services[0].Callers[0].Expired || reg.Services[0].Callers[1].Expired {
		t.Fatalf("latches %+v", reg.Services[0].Callers)
	}
	if r1, _ := revisionOf(t, path); r1 != r0+1 {
		t.Fatalf("latch revision %d, want %d", r1, r0+1)
	}
}

func TestSharedPreflightDecodesEachContentOnce(t *testing.T) {
	path := callersRegistry(t, Service{Name: "docs", Type: TypeProxy})
	a, _, err := SharedPreflight(path)
	if err != nil {
		t.Fatal(err)
	}
	b, _, _ := SharedPreflight(path)
	if a != b {
		t.Fatal("same content decoded twice")
	}
	if _, err := MutateService(path, "docs", func(svc Service) (Service, error) { svc.Tags = []string{"tag:web"}; return svc, nil }); err != nil {
		t.Fatal(err)
	}
	c, _, _ := SharedPreflight(path)
	if c == a || len(c.Services[0].Tags) != 1 {
		t.Fatalf("changed content served from the old snapshot: %+v", c.Services[0])
	}
	d, _, err := SharedPortalPreflight(path)
	if err != nil || d != c {
		t.Fatalf("portal reader did not share the snapshot: %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"schema_version":1,"services":[{"name":"docs"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SharedPreflight(path); err == nil {
		t.Fatal("broken registry served from cache")
	}
}
