package server

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/registry"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"
)

func TestAdmitFreezeAndUpstreamDeny(t *testing.T) {
	now := time.Date(2030, 3, 1, 0, 0, 0, 0, time.UTC)
	rt := newCallerRuntime()
	rt.policy = installedPolicy{
		blocks: []registry.Block{{
			ID: "b_test", Kind: registry.BlockKindFreeze, Scope: registry.BlockScope{Apps: []string{"app"}},
			Reason: "pause", By: "o", Revision: 1, CreatedAt: now,
		}},
		deny: []int{21118},
	}
	_, _, frozen := rt.admit(context.Background(), &trackedConn{service: "app"})
	if frozen.Reason != callerpolicy.ReasonFrozen {
		t.Fatalf("freeze admit = %+v", frozen)
	}
	_, _, open := rt.admit(context.Background(), &trackedConn{service: "other"})
	if open.Reason != "" {
		t.Fatalf("other app admitted with %+v", open)
	}
	var dialed atomic.Bool
	dial := rt.guardDial(func(context.Context, string, string) (net.Conn, error) {
		dialed.Store(true)
		return nil, nil
	})
	_, denyErr := dial(context.Background(), "tcp", "127.0.0.1:21118")
	if denyErr == nil {
		t.Fatal("denied port dialed")
	}
	var denied errUpstreamPortDenied
	if !errors.As(denyErr, &denied) || denied.port != 21118 {
		t.Fatalf("dial err = %T %v", denyErr, denyErr)
	}
	if _, allowErr := dial(context.Background(), "tcp", "127.0.0.1:9"); allowErr != nil || !dialed.Load() {
		t.Fatalf("allowed port: err=%v dialed=%v", allowErr, dialed.Load())
	}
}

// TestAdmittedConnectionRevokedAfterPolicyInstall checks conn_track
// registration under the read lock is not lost when the applier later
// installs a freeze: the admission/applier hand-off must revoke it.
func TestAdmittedConnectionRevokedAfterPolicyInstall(t *testing.T) {
	rt := newCallerRuntime()
	now := time.Date(2030, 3, 3, 0, 0, 0, 0, time.UTC)
	ctx, done := rt.conns.register(context.Background(), &trackedConn{service: "app"})
	defer done()
	rt.policy = installedPolicy{blocks: []registry.Block{{
		ID: "b3", Kind: registry.BlockKindFreeze, Scope: registry.BlockScope{Apps: []string{"app"}},
		Reason: "pause", By: "o", Revision: 3, CreatedAt: now,
	}}}
	ch := rt.revokePolicy(now)
	if len(ch) != 1 {
		t.Fatal("expected one revoked connection")
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("admitted connection not canceled within 2s after policy install")
	}
	done()
	select {
	case <-ch[0]:
	default:
		t.Fatal("revoke channel not closed after unregister")
	}
}

func TestRevokeIsolateHonorsAdmissionAttestation(t *testing.T) {
	rt := newCallerRuntime()
	now := time.Date(2030, 3, 4, 0, 0, 0, 0, time.UTC)
	tag := "tag:agent-x"
	admitted := newAttestation(&apitype.WhoIsResponse{
		Node: &tailcfg.Node{Tags: []string{tag}, StableID: tailcfg.StableNodeID("n1")},
	}, now)
	staleIdentify := func(context.Context) *attestation {
		return newAttestation(&apitype.WhoIsResponse{Node: &tailcfg.Node{}}, now)
	}
	ctx, done := rt.conns.register(context.Background(), &trackedConn{
		service: "app", att: admitted, identify: staleIdentify,
	})
	defer done()
	rt.policy = installedPolicy{blocks: []registry.Block{{
		ID: "b_iso", Kind: registry.BlockKindIsolate, Principal: tag,
		Scope: registry.BlockScope{Apps: []string{"app"}},
		Reason: "stop", By: "o", Revision: 4, CreatedAt: now,
	}}}
	ch := rt.revokePolicy(now)
	if len(ch) != 1 {
		t.Fatalf("revoke = %d channels, want isolate by admission tags", len(ch))
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("connection not canceled within 2s")
	}
}

func TestAdmitIdentifiesOnlyWhenIsolateNeedsCaller(t *testing.T) {
	rt := newCallerRuntime()
	now := time.Date(2030, 3, 5, 0, 0, 0, 0, time.UTC)
	tag := "tag:agent-x"
	calls := 0
	identify := func(context.Context) *attestation {
		calls++
		return newAttestation(&apitype.WhoIsResponse{
			Node: &tailcfg.Node{Tags: []string{tag}, StableID: tailcfg.StableNodeID("n1")},
		}, now)
	}
	_, done, d := rt.admit(context.Background(), &trackedConn{service: "app", identify: identify})
	defer done()
	if d.Reason != "" || calls != 0 {
		t.Fatalf("empty policy admit = %+v, identify calls = %d", d, calls)
	}
	rt.policy = installedPolicy{blocks: []registry.Block{{
		ID: "b_need", Kind: registry.BlockKindIsolate, Principal: "tag:other",
		Scope: registry.BlockScope{Apps: []string{"app"}},
		Reason: "stop", By: "o", Revision: 5, CreatedAt: now,
	}}}
	_, done2, d2 := rt.admit(context.Background(), &trackedConn{service: "app", identify: identify})
	defer done2()
	if d2.Reason != "" || calls != 1 {
		t.Fatalf("isolate-in-force admit = %+v, identify calls = %d, want one", d2, calls)
	}
}

// TestConcurrentAdmissionsAllRevokedOnFreeze is the admission/applier race
// guard: every entry registered before a freeze installs must appear in
// conn_track and be ended within 2s.
func TestConcurrentAdmissionsAllRevokedOnFreeze(t *testing.T) {
	rt := newCallerRuntime()
	now := time.Date(2030, 3, 6, 0, 0, 0, 0, time.UTC)
	const workers = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	type admission struct {
		ctx  context.Context
		done func()
	}
	var admits []admission
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			ctx, done, d := rt.admit(context.Background(), &trackedConn{service: "app"})
			if d.Reason != "" {
				t.Errorf("admit = %+v", d)
				return
			}
			mu.Lock()
			admits = append(admits, admission{ctx: ctx, done: done})
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(admits) != workers {
		t.Fatalf("admitted %d, want %d", len(admits), workers)
	}
	ctxs := make([]context.Context, len(admits))
	dones := make([]func(), len(admits))
	for i, a := range admits {
		ctxs[i], dones[i] = a.ctx, a.done
	}
	rt.policy = installedPolicy{blocks: []registry.Block{{
		ID: "b4", Kind: registry.BlockKindFreeze, Scope: registry.BlockScope{Apps: []string{"app"}},
		Reason: "pause", By: "o", Revision: 5, CreatedAt: now,
	}}}
	ch := rt.revokePolicy(now)
	if len(ch) != workers {
		t.Fatalf("revoked %d, want %d tracked admissions", len(ch), workers)
	}
	deadline := time.After(2 * time.Second)
	for i, ctx := range ctxs {
		select {
		case <-ctx.Done():
		case <-deadline:
			t.Fatalf("admission %d not canceled within 2s", i)
		}
	}
	for _, done := range dones {
		done()
	}
	waitAll := time.After(2 * time.Second)
	for i, closedCh := range ch {
		select {
		case <-closedCh:
		case <-waitAll:
			t.Fatalf("revoke channel %d not closed after unregister", i)
		}
	}
}

// TestFreezeEndsInFlightHTTPStream exercises revokePolicy through a real HTTP
// response wrapped by revocableWriter, not only context cancellation.
func TestFreezeEndsInFlightHTTPStream(t *testing.T) {
	rt := newCallerRuntime()
	now := time.Date(2030, 3, 7, 0, 0, 0, 0, time.UTC)
	serving := make(chan struct{})
	ended := make(chan struct{})
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(serving)
		w.WriteHeader(http.StatusOK)
		for {
			if _, err := w.Write([]byte("x")); err != nil {
				close(ended)
				return
			}
			select {
			case <-r.Context().Done():
				close(ended)
				return
			case <-time.After(25 * time.Millisecond):
			}
		}
	})
	svc := registry.Service{Name: "app", Type: registry.TypeProxy, Target: "http://127.0.0.1:9"}
	handler := rt.policyAdmission(svc, nil, backend)
	srv := httptest.NewServer(handler)
	defer srv.Close()
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		resp, err := http.Get(srv.URL + "/stream")
		if err != nil {
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
	}()
	select {
	case <-serving:
	case <-time.After(time.Second):
		t.Fatal("request did not reach backend")
	}
	rt.policyMu.Lock()
	rt.policy = installedPolicy{blocks: []registry.Block{{
		ID: "b5", Kind: registry.BlockKindFreeze, Scope: registry.BlockScope{Apps: []string{"app"}},
		Reason: "pause", By: "o", Revision: 6, CreatedAt: now,
	}}}
	rt.policyMu.Unlock()
	ch := rt.revokePolicy(now)
	select {
	case <-ended:
	case <-clientDone:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight HTTP stream not ended within 2s")
	}
	if len(ch) != 1 {
		t.Fatalf("revoked %d tracked streams, want 1", len(ch))
	}
	select {
	case <-clientDone:
	case <-time.After(time.Second):
		t.Fatal("client did not finish after revoke")
	}
}

func TestRevocableWriterWriteFailsAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	rw := newRevocableWriter(ctx, httptest.NewRecorder())
	cancel(serverCancel{reason: callerpolicy.ReasonFrozen})
	deadline := time.After(2 * time.Second)
	for {
		if _, err := rw.Write([]byte("x")); err != nil {
			return
		}
		select {
		case <-deadline:
			t.Fatal("write still succeeds 2s after revoke")
		default:
			time.Sleep(time.Millisecond)
		}
	}
}

func TestRevokePolicyEndsTrackedConnection(t *testing.T) {
	rt := newCallerRuntime()
	now := time.Date(2030, 3, 2, 0, 0, 0, 0, time.UTC)
	if waiting := rt.revokePolicy(now); len(waiting) != 0 {
		t.Fatal("empty policy revoked nothing")
	}
	ctx, done := rt.conns.register(context.Background(), &trackedConn{service: "app"})
	defer done()
	rt.policy = installedPolicy{blocks: []registry.Block{{
		ID: "b2", Kind: registry.BlockKindFreeze, Scope: registry.BlockScope{Apps: []string{"app"}},
		Reason: "stop", By: "o", Revision: 2, CreatedAt: now,
	}}}
	ch := rt.revokePolicy(now)
	if len(ch) != 1 {
		t.Fatal("expected one revoked connection")
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("tracked connection not canceled within 2s")
	}
	done()
	select {
	case <-ch[0]:
	default:
		t.Fatal("revoke channel not closed after unregister")
	}
}