package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/accesslog"
	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/registry"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"
)

// confirmFixture is a callerRuntime whose stored revision is whatever the
// test says and whose publishes are counted.
type confirmFixture struct {
	rt        *callerRuntime
	revision  atomic.Uint64
	stored    atomic.Bool
	publishes atomic.Int64
}

func newConfirmFixture(revision uint64, closeWait time.Duration) *confirmFixture {
	f := &confirmFixture{rt: newCallerRuntime()}
	f.revision.Store(revision)
	f.stored.Store(true)
	f.rt.closeWait = closeWait
	f.rt.publish = func() { f.publishes.Add(1) }
	f.rt.appliedRevisionFn = func(string, *registry.Registry) (uint64, bool, error) {
		return f.revision.Load(), f.stored.Load(), nil
	}
	return f
}

func freezeRegistry(now time.Time, revision uint64) *registry.Registry {
	return &registry.Registry{
		Blocks: []registry.Block{{ID: "b_c", Kind: registry.BlockKindFreeze, Scope: registry.BlockScope{Apps: []string{"app"}}, Reason: "pause", By: "o", Revision: revision, CreatedAt: now}},
		Policy: &registry.Policy{PolicyRevision: revision},
	}
}

func (f *confirmFixture) revisions() (uint64, uint64) { return f.rt.appliedRevisions() }

// policy_applied_revision is published only after every entry the apply
// ended has unregistered, not when the cancel was sent.
func TestConfirmOnceAppliesOnlyAfterEveryEndedEntryCloses(t *testing.T) {
	now := time.Date(2030, 4, 1, 0, 0, 0, 0, time.UTC)
	f := newConfirmFixture(7, 5*time.Second)
	ctx, done := f.rt.conns.register(context.Background(), &trackedConn{service: "app"})
	f.rt.applyPolicy(freezeRegistry(now, 7), now)
	if !revokedByPolicy(ctx) {
		t.Fatal("apply did not revoke the tracked entry")
	}
	result := make(chan bool, 1)
	go func() { result <- f.rt.confirmOnce(context.Background()) }()
	time.Sleep(150 * time.Millisecond)
	select {
	case <-result:
		t.Fatal("confirmation finished while the revoked entry was still registered")
	default:
	}
	if applied, pending := f.revisions(); applied != 0 || pending != 0 || f.publishes.Load() != 0 {
		t.Fatalf("published applied=%d pending=%d (%d publishes) before the entry closed", applied, pending, f.publishes.Load())
	}
	done()
	select {
	case repeat := <-result:
		if repeat {
			t.Fatal("confirmation asked to repeat after everything closed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("confirmation did not finish after the entry closed")
	}
	if applied, pending := f.revisions(); applied != 7 || pending != 0 || f.publishes.Load() != 1 {
		t.Fatalf("applied=%d pending=%d publishes=%d, want 7/0/1", applied, pending, f.publishes.Load())
	}
}

// An entry still open after closeWait: policy_close_pending is published and
// the revision is not applied until it closes.
func TestConfirmOncePublishesClosePendingUntilTheEntryCloses(t *testing.T) {
	now := time.Date(2030, 4, 2, 0, 0, 0, 0, time.UTC)
	f := newConfirmFixture(9, 50*time.Millisecond)
	_, done := f.rt.conns.register(context.Background(), &trackedConn{service: "app"})
	f.rt.applyPolicy(freezeRegistry(now, 9), now)
	if !f.rt.confirmOnce(context.Background()) {
		t.Fatal("timed-out confirmation did not ask to repeat")
	}
	if applied, pending := f.revisions(); applied != 0 || pending != 9 || f.publishes.Load() != 1 {
		t.Fatalf("after timeout applied=%d pending=%d publishes=%d, want 0/9/1", applied, pending, f.publishes.Load())
	}
	if !f.rt.confirmOnce(context.Background()) {
		t.Fatal("still-open entry stopped the confirmation")
	}
	if f.publishes.Load() != 1 {
		t.Fatalf("unchanged pending republished (%d publishes)", f.publishes.Load())
	}
	done()
	if f.rt.confirmOnce(context.Background()) {
		t.Fatal("confirmation asked to repeat after the entry closed")
	}
	if applied, pending := f.revisions(); applied != 9 || pending != 0 || f.publishes.Load() != 2 {
		t.Fatalf("after close applied=%d pending=%d publishes=%d, want 9/0/2", applied, pending, f.publishes.Load())
	}
}

// The revision is read only while the stored policy is the applied one; a
// newer apply during the wait replaces the target and the older revision is
// never published.
func TestConfirmOnceNeverPublishesARevisionNotStoredOrSuperseded(t *testing.T) {
	now := time.Date(2030, 4, 3, 0, 0, 0, 0, time.UTC)
	f := newConfirmFixture(3, time.Second)
	f.stored.Store(false)
	f.rt.applyPolicy(freezeRegistry(now, 3), now)
	if !f.rt.confirmOnce(context.Background()) {
		t.Fatal("busy or newer stored policy did not retry")
	}
	if applied, _ := f.revisions(); applied != 0 || f.publishes.Load() != 0 {
		t.Fatalf("published applied=%d while the stored policy was not the applied one", applied)
	}
	f.stored.Store(true)
	newer := freezeRegistry(now, 4)
	f.rt.appliedRevisionFn = func(string, *registry.Registry) (uint64, bool, error) {
		// A newer apply lands while this confirmation reads revision 3.
		f.rt.confirmMu.Lock()
		f.rt.confirmTarget = newer
		f.rt.confirmMu.Unlock()
		return 3, true, nil
	}
	if !f.rt.confirmOnce(context.Background()) {
		t.Fatal("superseded confirmation did not repeat for the newer target")
	}
	if applied, _ := f.revisions(); applied != 0 || f.publishes.Load() != 0 {
		t.Fatalf("superseded revision published (applied=%d)", applied)
	}
	f.rt.appliedRevisionFn = func(_ string, target *registry.Registry) (uint64, bool, error) {
		if target != newer {
			t.Errorf("confirmation read the revision for a stale target")
		}
		return 4, true, nil
	}
	if f.rt.confirmOnce(context.Background()) {
		t.Fatal("final confirmation asked to repeat")
	}
	if applied, _ := f.revisions(); applied != 4 || f.publishes.Load() != 1 {
		t.Fatalf("applied=%d publishes=%d, want 4/1", applied, f.publishes.Load())
	}
}

// confirmLoop is what the daemon runs: an apply kicks it, it publishes, and
// it returns when its context ends.
func TestConfirmLoopPublishesAfterAnApplyAndStopsWithItsContext(t *testing.T) {
	now := time.Date(2030, 4, 4, 0, 0, 0, 0, time.UTC)
	f := newConfirmFixture(11, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { f.rt.confirmLoop(ctx); close(stopped) }()
	_, done := f.rt.conns.register(context.Background(), &trackedConn{service: "app"})
	f.rt.applyPolicy(freezeRegistry(now, 11), now)
	time.AfterFunc(100*time.Millisecond, done)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if applied, _ := f.revisions(); applied == 11 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("confirmLoop did not publish revision 11 within 2s")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("confirmLoop ignored its context")
	}
}

// A block written to disk is enforced by a daemon that starts afterwards:
// the policy survives a restart through the registry, with its revision.
func TestBlockPersistsAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	if _, err := registry.Add(path, registry.Service{Name: "app", Type: registry.TypeProxy, Target: "http://127.0.0.1:3000"}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2030, 4, 5, 0, 0, 0, 0, time.UTC)
	change, err := registry.AddBlock(context.Background(), path, registry.BlockRequest{
		Kind: registry.BlockKindFreeze, Scope: registry.BlockScope{Apps: []string{"app"}}, Reason: "pause", By: "o", Now: now,
	})
	if err != nil || !change.Changed || change.Revision == 0 {
		t.Fatalf("AddBlock = %+v, %v", change, err)
	}
	reg, _, err := registry.LoadForRuntime(path)
	if err != nil {
		t.Fatal(err)
	}
	rt := newCallerRuntime()
	rt.appliedRevisionFn = func(string, *registry.Registry) (uint64, bool, error) { return change.Revision, true, nil }
	rt.applyPolicy(reg, now)
	if _, _, d := rt.admit(context.Background(), &trackedConn{service: "app"}); d.Reason != callerpolicy.ReasonFrozen {
		t.Fatalf("restarted daemon admitted a frozen app: %+v", d)
	}
	if rt.confirmOnce(context.Background()) {
		t.Fatal("confirmation asked to repeat with nothing open")
	}
	if applied, _ := rt.appliedRevisions(); applied != change.Revision {
		t.Fatalf("restarted daemon applied revision %d, want %d", applied, change.Revision)
	}
	if issued, err := registry.ReadPolicyRevision(path); err != nil || issued != change.Revision {
		t.Fatalf("persisted revision %d, %v, want %d", issued, err, change.Revision)
	}
}

// resolvingCapture resolves identity off the serving path, as the access
// log store does.
type resolvingCapture struct{ wg sync.WaitGroup }

func (c *resolvingCapture) Record(accesslog.Event) bool { return true }
func (c *resolvingCapture) RecordResolved(_ accesslog.Event, resolve func() accesslog.Identity) bool {
	c.wg.Add(1)
	go func() { defer c.wg.Done(); resolve() }()
	return true
}

// A TCP connection's policy attestation shares its access log's LocalAPI
// WhoIs (one call for both, even though both miss the cache together), is
// recorded without delaying the proxied bytes, and decides isolates: one
// naming another node leaves it open; any tag isolate on the app ends it,
// because a cached identity's tags are never trusted to spare an entry.
func TestTCPAttestationSharesTheAccessLogWhoIsAndDecidesIsolates(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	var calls atomic.Int64
	who := &apitype.WhoIsResponse{
		UserProfile: &tailcfg.UserProfile{LoginName: "agent"},
		Node:        &tailcfg.Node{ComputedName: "agent-1", Tags: []string{"tag:agent-x"}, StableID: "n1"},
	}
	client := &LocalClient{OmitAuth: true, Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		time.Sleep(300 * time.Millisecond) // both lookups miss the cache together
		body, _ := json.Marshal(who)
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})}
	rt := newCallerRuntime()
	capture := &resolvingCapture{}
	opts := &tcpAccessOptions{writer: capture, identity: NewStaticIdentityResolver(client), now: time.Now, policy: rt}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), tcpAccessKey{}, opts))
	defer cancel()
	go serveTCP(ctx, ln, backend.Addr().String(), "app")
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	start := time.Now()
	buf := make([]byte, 2)
	if _, err := io.WriteString(conn, "hi"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "hi" {
		t.Fatalf("echo %q, %v", buf, err)
	}
	if elapsed := time.Since(start); elapsed >= 300*time.Millisecond {
		t.Fatalf("first bytes took %v: the WhoIs ran before proxying", elapsed)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !tcpEntryAttested(rt) {
		if time.Now().After(deadline) {
			t.Fatal("no attestation recorded on the TCP entry")
		}
		time.Sleep(5 * time.Millisecond)
	}
	capture.wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("LocalAPI WhoIs calls = %d, want the access log and the attestation to share 1", got)
	}
	now := time.Now()
	isolate := func(id, principal string, rev uint64) *registry.Registry {
		return &registry.Registry{Blocks: []registry.Block{{ID: id, Kind: registry.BlockKindIsolate, Principal: principal, Scope: registry.BlockScope{Apps: []string{"app"}}, Reason: "stop", By: "o", Revision: rev, CreatedAt: now}}}
	}
	rt.applyPolicy(isolate("b_other", "node:n2", 1), now)
	if _, err := io.WriteString(conn, "ok"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ok" {
		t.Fatalf("isolate of another node ended the connection: %q, %v", buf, err)
	}
	rt.applyPolicy(isolate("b_t", "tag:unrelated", 2), now)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, err := conn.Read(buf); err == nil {
		t.Fatalf("cache-attested connection survived a tag isolate (read %d bytes)", n)
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("tag isolate did not end the cache-attested connection within 2s")
	}
}

func tcpEntryAttested(rt *callerRuntime) bool {
	rt.conns.mu.Lock()
	defer rt.conns.mu.Unlock()
	for _, e := range rt.conns.entries {
		if e.service == "app" && e.att != nil {
			return true
		}
	}
	return false
}
