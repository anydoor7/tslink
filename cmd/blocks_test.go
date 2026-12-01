package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/mcpaudit"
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

// The block is saved before confirmation starts: a daemon that cannot be
// identified, or a snapshot that cannot be read, is uncertain liveness and
// ends as block_pending_apply ("saved"), never as an error that claims
// nothing was written.
func TestConfirmPolicyWriteUncertainLivenessIsPending(t *testing.T) {
	for name, fakes := range map[string]func(uint64) *confirmFakes{
		"unidentifiable daemon": func(rev uint64) *confirmFakes {
			return &confirmFakes{liveErr: errors.New("process 1 is not tslink"), snapshots: []*tsRuntime.Snapshot{{DaemonInstanceID: "pid:1/start:1", PolicyAppliedRevision: rev}}}
		},
		"unreadable snapshot": func(uint64) *confirmFakes {
			return &confirmFakes{liveID: "pid:1/start:1", snapErr: errors.New("unexpected end of JSON input")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			regPath := blocksFixture(t)
			result, err := isolateContext(context.Background(), regPath, isolateArguments{Principal: "tag:agent", Apps: []string{"web"}, Reason: "test"})
			if err != nil || result.Block == nil {
				t.Fatal(err)
			}
			installConfirmFakes(t, regPath, fakes(result.Revision))
			_, err = confirmPolicyWrite(result.Revision, result.Block.ID, true)
			wantCode(t, err, codeBlockPendingApply, output.ExitError)
			if exists, err := blockExistsInRegistry(result.Block.ID); err != nil || !exists {
				t.Fatalf("block saved = %v, %v", exists, err)
			}
		})
	}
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

// unblock lifts a block only after its intent is in the audit journal: the
// journal holds the intent before the completion, and the block is gone.
func TestUnblockRecordsIntentBeforeRemoving(t *testing.T) {
	regPath := blocksFixture(t)
	added, err := isolateContext(context.Background(), regPath, isolateArguments{Principal: "tag:agent", Apps: []string{"web"}, Reason: "test"})
	if err != nil || added.Block == nil {
		t.Fatal(err)
	}
	journal := mcpaudit.Journal{Path: filepath.Join(filepath.Dir(regPath), "mcp-audit.json")}
	before, _ := journal.Read()
	result, err := unblockContext(context.Background(), regPath, unblockArguments{ID: added.Block.ID})
	if err != nil || !result.Changed || result.Revision <= added.Revision {
		t.Fatalf("unblock = %+v, %v", result, err)
	}
	if exists, err := blockExistsInRegistry(added.Block.ID); err != nil || exists {
		t.Fatalf("block still stored after unblock: %v, %v", exists, err)
	}
	entries, err := journal.Read()
	if err != nil {
		t.Fatal(err)
	}
	var phases []string
	for _, e := range entries[len(before):] {
		if e.Tool == "unblock" {
			phases = append(phases, e.Phase)
		}
	}
	if !slices.Equal(phases, []string{"intent", "completion"}) {
		t.Fatalf("unblock audit phases %v, want intent then completion", phases)
	}
}

// Audit asymmetry: when the intent cannot be journaled the block stays,
// while a stop with the same broken journal is still saved (with a warning).
func TestUnblockRefusedWhenItsIntentCannotBeAudited(t *testing.T) {
	regPath := blocksFixture(t)
	added, err := isolateContext(context.Background(), regPath, isolateArguments{Principal: "tag:agent", Apps: []string{"web"}, Reason: "test"})
	if err != nil || added.Block == nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(filepath.Dir(regPath), "mcp-audit.json")
	if err := os.RemoveAll(journalPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(journalPath, 0o700); err != nil { // a journal that cannot be written
		t.Fatal(err)
	}
	if _, err := unblockContext(context.Background(), regPath, unblockArguments{ID: added.Block.ID}); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("unblock with a broken audit journal = %v, want a refusal", err)
	}
	if exists, err := blockExistsInRegistry(added.Block.ID); err != nil || !exists {
		t.Fatalf("block lifted without an audit intent: %v, %v", exists, err)
	}
	stop, err := freezeContext(context.Background(), regPath, freezeArguments{Apps: []string{"docs"}, Reason: "stop"})
	if err != nil || !stop.Changed || stop.AuditWarning == "" {
		t.Fatalf("freeze with a broken audit journal = %+v, %v, want saved with a warning", stop, err)
	}
}

// Two owners lifting blocks at once: each block is removed exactly once,
// the other unblock of the same id is not found, and nothing else changes.
func TestConcurrentUnblock(t *testing.T) {
	regPath := blocksFixture(t)
	var ids []string
	for _, app := range []string{"web", "docs"} {
		r, err := isolateContext(context.Background(), regPath, isolateArguments{Principal: "tag:agent", Apps: []string{app}, Reason: "test"})
		if err != nil || r.Block == nil {
			t.Fatal(err)
		}
		ids = append(ids, r.Block.ID)
	}
	keep, err := freezeContext(context.Background(), regPath, freezeArguments{Apps: []string{"web"}, Reason: "keep"})
	if err != nil || keep.Block == nil {
		t.Fatal(err)
	}
	type outcome struct {
		id      string
		changed bool
		err     error
	}
	results := make(chan outcome, 4)
	var wg sync.WaitGroup
	for _, id := range []string{ids[0], ids[0], ids[1], ids[1]} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := unblockContext(context.Background(), regPath, unblockArguments{ID: id})
			results <- outcome{id, r.Changed, err}
		}()
	}
	wg.Wait()
	close(results)
	removed := map[string]int{}
	for r := range results {
		switch {
		case r.err == nil && r.changed:
			removed[r.id]++
		case r.err != nil:
			var coded registry.CodedError
			if !errors.As(r.err, &coded) || coded.Code != "block_not_found" {
				t.Fatalf("unblock %s: %v, want block_not_found for the losing call", r.id, r.err)
			}
		default:
			t.Fatalf("unblock %s reported no change and no error", r.id)
		}
	}
	if removed[ids[0]] != 1 || removed[ids[1]] != 1 {
		t.Fatalf("removals %v, want each block removed exactly once", removed)
	}
	reg, _, err := registry.LoadForRuntime(regPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Blocks) != 1 || reg.Blocks[0].ID != keep.Block.ID {
		t.Fatalf("blocks after concurrent unblock = %+v, want only %s", reg.Blocks, keep.Block.ID)
	}
}

// deny-ports: a registered target on a listed port refuses the write;
// otherwise the list is stored, read back, and clearing it (a widening)
// needs its audit intent first.
func TestBlocksDenyPorts(t *testing.T) {
	regPath := blocksFixture(t)
	if _, err := setDenyPorts(context.Background(), regPath, []int{3000}); err == nil || !strings.Contains(err.Error(), "change the target first") {
		t.Fatalf("deny of a registered target's port = %v, want refusal", err)
	}
	data, err := runBlocksRoot(t, "blocks", "deny-ports", "7000", "7001", "7000")
	if err != nil {
		t.Fatal(err)
	}
	if data["changed"] != true || fmt.Sprint(data["upstream_deny_ports"]) != "[7000 7001]" {
		t.Fatalf("set = %v", data)
	}
	data, err = runBlocksRoot(t, "blocks", "deny-ports")
	if err != nil || fmt.Sprint(data["upstream_deny_ports"]) != "[7000 7001]" {
		t.Fatalf("show = %v, %v", data, err)
	}
	journalPath := filepath.Join(filepath.Dir(regPath), "mcp-audit.json")
	if err := os.RemoveAll(journalPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(journalPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := setDenyPorts(context.Background(), regPath, nil); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("clear with a broken audit journal = %v, want refusal", err)
	}
	if ports, _ := storedDenyPorts(regPath); !slices.Equal(ports, []int{7000, 7001}) {
		t.Fatalf("ports after refused clear = %v", ports)
	}
	if r, err := setDenyPorts(context.Background(), regPath, []int{7000, 7001, 7002}); err != nil || !r.Changed || r.AuditWarning == "" {
		t.Fatalf("narrowing with a broken journal = %+v, %v, want saved with a warning", r, err)
	}
	if err := os.Remove(journalPath); err != nil {
		t.Fatal(err)
	}
	if _, err := runBlocksRoot(t, "blocks", "deny-ports", "--clear"); err != nil {
		t.Fatal(err)
	}
	if ports, _ := storedDenyPorts(regPath); len(ports) != 0 {
		t.Fatalf("ports after clear = %v", ports)
	}
}

// A pool-scoped block needs a daemon that enforces route pools: a daemon
// advertising blocks but not pools refuses it rather than reporting a block
// that matches nothing as applied.
func TestPoolScopedBlockNeedsThePoolsCapability(t *testing.T) {
	regPath := blocksFixture(t)
	installGateFakes(t, &gateFakes{liveID: "pid:1/start:1", snapshot: &tsRuntime.Snapshot{DaemonInstanceID: "pid:1/start:1", Capabilities: []string{callerpolicy.CapabilityCallers, callerpolicy.CapabilityBlocks, callerpolicy.CapabilityUpstreamDeny}}})
	_, err := freezeContext(context.Background(), regPath, freezeArguments{Pools: []string{"previews"}, Reason: "stop"})
	wantCode(t, err, codeDaemonUpgradeRequired, output.ExitConflict)
	if reg, _, lerr := registry.LoadForRuntime(regPath); lerr != nil || len(reg.Blocks) != 0 {
		t.Fatalf("pool block stored without the pools capability: %v, %v", reg.Blocks, lerr)
	}
}
