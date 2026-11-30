package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/mcpscope"
	"github.com/anydoor7/tslink/internal/output"
	"github.com/anydoor7/tslink/internal/registry"
	tsRuntime "github.com/anydoor7/tslink/internal/runtime"
)

func blocksFixture(t *testing.T) string {
	t.Helper()
	paths := gatewayCommandPaths(t)
	if _, err := registry.Add(paths.Registry, registry.Service{Name: "web", Type: registry.TypeProxy, Target: "http://localhost:3000"}); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Add(paths.Registry, registry.Service{Name: "docs", Type: registry.TypeProxy, Target: "http://localhost:4000"}); err != nil {
		t.Fatal(err)
	}
	installGateFakes(t, &gateFakes{stopped: true})
	return paths.Registry
}

func runBlocksRoot(t *testing.T, args ...string) (map[string]any, error) {
	t.Helper()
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

func TestIsolateFreezeScopeAuthorization(t *testing.T) {
	regPath := blocksFixture(t)
	ctx := mcpscope.WithSession(context.Background(), mcpscope.Session{
		Who: "tag:ops", Scope: mcpscope.Scope{Role: "app-operator", Apps: []string{"web"}, MaxDuration: "24h"},
	})
	_, err := isolateContext(ctx, regPath, isolateArguments{Principal: "tag:agent", Apps: []string{"web"}, Reason: "test"})
	if err != nil {
		t.Fatalf("scoped isolate web = %v", err)
	}
	_, err = isolateContext(ctx, regPath, isolateArguments{Principal: "tag:agent", Apps: []string{"docs"}, Reason: "test"})
	if !errors.As(err, new(mcpscope.Denied)) {
		t.Fatalf("scoped isolate docs = %v, want scope denied", err)
	}
	_, err = isolateContext(ctx, regPath, isolateArguments{Principal: "tag:agent", All: true, Reason: "test"})
	if !errors.As(err, new(mcpscope.Denied)) {
		t.Fatalf("scoped isolate --all = %v, want scope denied", err)
	}
	_, err = freezeContext(ctx, regPath, freezeArguments{Pools: []string{"previews"}, Reason: "test"})
	if !errors.As(err, new(mcpscope.Denied)) {
		t.Fatalf("scoped freeze pool = %v, want scope denied", err)
	}
	_, err = unblockContext(ctx, regPath, unblockArguments{ID: "b_missing"})
	if !errors.As(err, new(mcpscope.Denied)) {
		t.Fatalf("scoped unblock = %v, want scope denied", err)
	}
}

func TestCapabilityGateIntegrationWithBlocks(t *testing.T) {
	regPath := blocksFixture(t)
	f := gateFakes{liveID: "pid:1/start:1", snapshot: &tsRuntime.Snapshot{DaemonInstanceID: "pid:1/start:1", Capabilities: []string{"callers"}}}
	installGateFakes(t, &f)
	_, err := isolateContext(context.Background(), regPath, isolateArguments{Principal: "tag:agent", Apps: []string{"web"}, Reason: "test"})
	wantCode(t, err, codeDaemonUpgradeRequired, output.ExitConflict)
}

type confirmFakes struct {
	liveID    string
	liveErr   error
	snapshots []*tsRuntime.Snapshot
	snapIndex int
	snapErr   error
}

func installConfirmFakes(t *testing.T, regPath string, f *confirmFakes) {
	t.Helper()
	dir := filepath.Dir(regPath)
	oldPID, oldRuntime, oldLoad, oldInst, oldPath := policyConfirmPIDPathFn, policyConfirmRuntimePathFn, policyConfirmLoadRuntimeFn, policyConfirmInstanceIDFn, registryPathFn
	oldWait, oldPoll, oldNow := policyConfirmWaitFn, policyConfirmPollFn, policyConfirmNowFn
	t.Cleanup(func() {
		policyConfirmPIDPathFn, policyConfirmRuntimePathFn, policyConfirmLoadRuntimeFn, policyConfirmInstanceIDFn, registryPathFn = oldPID, oldRuntime, oldLoad, oldInst, oldPath
		policyConfirmWaitFn, policyConfirmPollFn, policyConfirmNowFn = oldWait, oldPoll, oldNow
	})
	policyConfirmWaitFn = func() time.Duration { return 50 * time.Millisecond }
	policyConfirmPollFn = func() time.Duration { return time.Millisecond }
	start := time.Now()
	advance := 0
	policyConfirmNowFn = func() time.Time {
		advance++
		return start.Add(time.Duration(advance*20) * time.Millisecond)
	}
	policyConfirmPIDPathFn = func() (string, error) { return filepath.Join(dir, "tslink.pid"), nil }
	policyConfirmRuntimePathFn = func() (string, error) { return filepath.Join(dir, "runtime.json"), nil }
	policyConfirmInstanceIDFn = func(string) (string, error) { return f.liveID, f.liveErr }
	policyConfirmLoadRuntimeFn = func(string) (*tsRuntime.Snapshot, error) {
		if f.snapErr != nil {
			return nil, f.snapErr
		}
		if len(f.snapshots) == 0 {
			return &tsRuntime.Snapshot{}, nil
		}
		i := min(f.snapIndex, len(f.snapshots)-1)
		f.snapIndex++
		return f.snapshots[i], nil
	}
	registryPathFn = func() (string, error) { return regPath, nil }
}

func TestConfirmPolicyWriteApplied(t *testing.T) {
	regPath := blocksFixture(t)
	result, err := isolateContext(context.Background(), regPath, isolateArguments{Principal: "tag:agent", Apps: []string{"web"}, Reason: "test"})
	if err != nil || result.Block == nil {
		t.Fatal(err)
	}
	installConfirmFakes(t, regPath, &confirmFakes{
		liveID:    "pid:1/start:1",
		snapshots: []*tsRuntime.Snapshot{{DaemonInstanceID: "pid:1/start:1", PolicyAppliedRevision: result.Revision}},
	})
	msg, err := confirmPolicyWrite(result.Revision, result.Block.ID, true)
	if err != nil || msg == "" {
		t.Fatalf("confirm = (%q, %v)", msg, err)
	}
}

func TestConfirmPolicyWritePending(t *testing.T) {
	regPath := blocksFixture(t)
	result, err := isolateContext(context.Background(), regPath, isolateArguments{Principal: "tag:agent", Apps: []string{"web"}, Reason: "test"})
	if err != nil || result.Block == nil {
		t.Fatal(err)
	}
	installConfirmFakes(t, regPath, &confirmFakes{
		liveID:    "pid:1/start:1",
		snapshots: []*tsRuntime.Snapshot{{DaemonInstanceID: "pid:1/start:1", PolicyAppliedRevision: result.Revision - 1}},
	})
	_, err = confirmPolicyWrite(result.Revision, result.Block.ID, true)
	wantCode(t, err, codeBlockPendingApply, output.ExitError)
}

func TestConfirmPolicyWriteClosePending(t *testing.T) {
	regPath := blocksFixture(t)
	result, err := isolateContext(context.Background(), regPath, isolateArguments{Principal: "tag:agent", Apps: []string{"web"}, Reason: "test"})
	if err != nil || result.Block == nil {
		t.Fatal(err)
	}
	installConfirmFakes(t, regPath, &confirmFakes{
		liveID: "pid:1/start:1",
		snapshots: []*tsRuntime.Snapshot{{
			DaemonInstanceID: "pid:1/start:1", PolicyAppliedRevision: result.Revision - 1, PolicyClosePending: result.Revision,
		}},
	})
	_, err = confirmPolicyWrite(result.Revision, "", true)
	wantCode(t, err, codeBlockPendingApply, output.ExitError)
}

func TestConfirmPolicyWritePartialSnapshotThenApplied(t *testing.T) {
	regPath := blocksFixture(t)
	result, err := isolateContext(context.Background(), regPath, isolateArguments{Principal: "tag:agent", Apps: []string{"web"}, Reason: "test"})
	if err != nil || result.Block == nil {
		t.Fatal(err)
	}
	installConfirmFakes(t, regPath, &confirmFakes{
		liveID: "pid:1/start:1",
		snapshots: []*tsRuntime.Snapshot{
			{Partial: true, DaemonInstanceID: "pid:1/start:1", PolicyAppliedRevision: result.Revision - 1},
			{DaemonInstanceID: "pid:1/start:1", PolicyAppliedRevision: result.Revision},
		},
	})
	msg, err := confirmPolicyWrite(result.Revision, result.Block.ID, true)
	if err != nil || msg == "" {
		t.Fatalf("confirm = (%q, %v)", msg, err)
	}
}

func TestConfirmPolicyWriteDaemonReplacementPending(t *testing.T) {
	regPath := blocksFixture(t)
	result, err := isolateContext(context.Background(), regPath, isolateArguments{Principal: "tag:agent", Apps: []string{"web"}, Reason: "test"})
	if err != nil || result.Block == nil {
		t.Fatal(err)
	}
	installConfirmFakes(t, regPath, &confirmFakes{
		liveID: "pid:2/start:1",
		snapshots: []*tsRuntime.Snapshot{
			{DaemonInstanceID: "pid:1/start:0", PolicyAppliedRevision: result.Revision},
		},
	})
	_, err = confirmPolicyWrite(result.Revision, result.Block.ID, true)
	wantCode(t, err, codeBlockPendingApply, output.ExitError)
}

func TestConfirmPolicyWriteStaleInstanceIDError(t *testing.T) {
	regPath := blocksFixture(t)
	result, err := isolateContext(context.Background(), regPath, isolateArguments{Principal: "tag:agent", Apps: []string{"web"}, Reason: "test"})
	if err != nil || result.Block == nil {
		t.Fatal(err)
	}
	installConfirmFakes(t, regPath, &confirmFakes{
		liveErr: errors.New("process 1 is not tslink"),
		snapshots: []*tsRuntime.Snapshot{
			{DaemonInstanceID: "pid:1/start:1", PolicyAppliedRevision: result.Revision},
		},
	})
	_, err = confirmPolicyWrite(result.Revision, result.Block.ID, true)
	wantCode(t, err, codeDaemonCapabilityUnverified, output.ExitError)
}

func TestConfirmPolicyWriteSuperseded(t *testing.T) {
	regPath := blocksFixture(t)
	result, err := isolateContext(context.Background(), regPath, isolateArguments{Principal: "tag:agent", Apps: []string{"web"}, Reason: "test"})
	if err != nil || result.Block == nil {
		t.Fatal(err)
	}
	id := result.Block.ID
	if _, err := registry.RemoveBlock(context.Background(), regPath, id, nil); err != nil {
		t.Fatal(err)
	}
	installConfirmFakes(t, regPath, &confirmFakes{
		liveID:    "pid:1/start:1",
		snapshots: []*tsRuntime.Snapshot{{DaemonInstanceID: "pid:1/start:1", PolicyAppliedRevision: result.Revision + 1}},
	})
	_, err = confirmPolicyWrite(result.Revision, id, true)
	wantCode(t, err, codeBlockSuperseded, output.ExitError)
}

func TestBlocksCLIIsolateAndList(t *testing.T) {
	blocksFixture(t)
	data, err := runBlocksRoot(t, "isolate", "tag:agent", "--app", "web", "--reason", "loop")
	if err != nil {
		t.Fatal(err)
	}
	if data["changed"] != true || data["daemon_running"] != false || data["applied"] != false {
		t.Fatalf("isolate: %v", data)
	}
	block := data["block"].(map[string]any)
	if block["kind"] != registry.BlockKindIsolate || block["principal"] != "tag:agent" {
		t.Fatalf("block = %v", block)
	}
	list, err := runBlocksRoot(t, "blocks", "list")
	if err != nil {
		t.Fatal(err)
	}
	blocks := list["blocks"].([]any)
	if len(blocks) != 1 {
		t.Fatalf("blocks = %v", blocks)
	}
}

func TestFreezeAllRequiresOwnerContext(t *testing.T) {
	regPath := blocksFixture(t)
	ctx := mcpscope.WithSession(context.Background(), mcpscope.Session{
		Who: "tag:ops", Scope: mcpscope.Scope{Role: "app-operator", Apps: []string{"web"}, MaxDuration: "24h"},
	})
	_, err := freezeContext(ctx, regPath, freezeArguments{All: true, Reason: "stop"})
	if !errors.As(err, new(mcpscope.Denied)) {
		t.Fatalf("app-operator freeze --all = %v", err)
	}
}

func TestBlocksCapabilityAdvertised(t *testing.T) {
	if !slices.Contains(callerpolicy.Capabilities(), callerpolicy.CapabilityBlocks) {
		t.Fatalf("capabilities %v missing blocks", callerpolicy.Capabilities())
	}
}