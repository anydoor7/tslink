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
		Scope:  registry.BlockScope{Apps: []string{"app"}},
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
		Scope:  registry.BlockScope{Apps: []string{"app"}},
		Reason: "stop", By: "o", Revision: 5, CreatedAt: now,
	}}}
	_, done2, d2 := rt.admit(context.Background(), &trackedConn{service: "app", identify: identify})
	defer done2()
	if d2.Reason != "" || calls != 1 {
		t.Fatalf("isolate-in-force admit = %+v, identify calls = %d, want one", d2, calls)
	}
}

// TestRevokeEndsEveryEntryAdmittedBeforeTheFreeze checks that revokePolicy
// finds and ends every tracked entry when many were admitted, and that each
// unregister closes its channel. Admission racing the applier is
// TestAdmissionRacingApplyLeavesNoAdmittedEntry.
func TestRevokeEndsEveryEntryAdmittedBeforeTheFreeze(t *testing.T) {
	rt := newCallerRuntime()
	now := time.Date(2030, 3, 6, 0, 0, 0, 0, time.UTC)
	const entries = 16
	ctxs := make([]context.Context, entries)
	dones := make([]func(), entries)
	for i := range entries {
		ctx, done, d := rt.admit(context.Background(), &trackedConn{service: "app"})
		if d.Reason != "" {
			t.Fatalf("admit = %+v", d)
		}
		ctxs[i], dones[i] = ctx, done
	}
	rt.policy = installedPolicy{blocks: []registry.Block{{
		ID: "b4", Kind: registry.BlockKindFreeze, Scope: registry.BlockScope{Apps: []string{"app"}},
		Reason: "pause", By: "o", Revision: 5, CreatedAt: now,
	}}}
	ch := rt.revokePolicy(now)
	if len(ch) != entries {
		t.Fatalf("revoked %d, want %d tracked admissions", len(ch), entries)
	}
	for i, ctx := range ctxs {
		if !revokedByPolicy(ctx) {
			t.Fatalf("admission %d: cause %v, want a policy revocation", i, context.Cause(ctx))
		}
	}
	for _, done := range dones {
		done()
	}
	for i, closedCh := range ch {
		if !isClosed(closedCh) {
			t.Fatalf("revoke channel %d not closed after unregister", i)
		}
	}
}

// TestAdmissionRacingApplyLeavesNoAdmittedEntry runs admissions on several
// goroutines while applyPolicy installs a block that refuses all of them:
// every admission that succeeded must end up revoked (it was admitted under
// the previous policy and so is tracked when the applier revokes), and once
// applyPolicy returned no admission succeeds. The isolate case exercises the
// WhoIs an admission makes outside the lock and then decides again.
func TestAdmissionRacingApplyLeavesNoAdmittedEntry(t *testing.T) {
	now := time.Date(2030, 3, 8, 0, 0, 0, 0, time.UTC)
	tag := "tag:agent-x"
	for _, tc := range []struct {
		name  string
		block registry.Block
	}{
		{"freeze", registry.Block{ID: "b_f", Kind: registry.BlockKindFreeze, Scope: registry.BlockScope{Apps: []string{"app"}}, Reason: "pause", By: "o", Revision: 2, CreatedAt: now}},
		{"isolate", registry.Block{ID: "b_i", Kind: registry.BlockKindIsolate, Principal: tag, Scope: registry.BlockScope{Apps: []string{"app"}}, Reason: "stop", By: "o", Revision: 2, CreatedAt: now}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			identify := func(context.Context) *attestation {
				return newAttestation(&apitype.WhoIsResponse{Node: &tailcfg.Node{Tags: []string{tag}, StableID: "n1"}}, now)
			}
			admitOne := func(rt *callerRuntime) (context.Context, func(), bool) {
				ctx, done, d := rt.admit(context.Background(), &trackedConn{service: "app", identify: identify})
				return ctx, done, d.Reason == ""
			}
			for round := range 25 {
				rt := newCallerRuntime()
				var mu sync.Mutex
				var admitted []context.Context
				var dones []func()
				stop := make(chan struct{})
				started := make(chan struct{}, 8)
				var wg sync.WaitGroup
				for range 8 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						started <- struct{}{}
						for {
							select {
							case <-stop:
								return
							default:
							}
							if ctx, done, ok := admitOne(rt); ok {
								mu.Lock()
								admitted, dones = append(admitted, ctx), append(dones, done)
								mu.Unlock()
							}
						}
					}()
				}
				for range 8 {
					<-started
				}
				rt.applyPolicy(&registry.Registry{Blocks: []registry.Block{tc.block}}, now)
				if _, done, ok := admitOne(rt); ok {
					done()
					t.Fatalf("round %d: admitted after applyPolicy returned", round)
				}
				close(stop)
				wg.Wait()
				for i, ctx := range admitted {
					if !revokedByPolicy(ctx) {
						t.Fatalf("round %d: admission %d of %d escaped the block (cause %v)", round, i, len(admitted), context.Cause(ctx))
					}
				}
				for _, done := range dones {
					done()
				}
			}
		})
	}
}

// TestFreezeCutsWritesOfAHandlerIgnoringItsContext proves the writer cut,
// not only context cancellation: the handler never looks at r.Context() and
// keeps writing to a client that keeps reading, so only revocableWriter can
// end it, with the revocation as the write error.
func TestFreezeCutsWritesOfAHandlerIgnoringItsContext(t *testing.T) {
	rt := newCallerRuntime()
	now := time.Date(2030, 3, 7, 0, 0, 0, 0, time.UTC)
	serving := make(chan struct{})
	writeErr := make(chan error, 1)
	// testDone only lets a failing run shut the server down.
	testDone := make(chan struct{})
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		close(serving)
		for {
			if _, err := w.Write([]byte("x")); err != nil {
				writeErr <- err
				return
			}
			select {
			case <-testDone:
				return
			default:
			}
			http.NewResponseController(w).Flush()
			time.Sleep(5 * time.Millisecond)
		}
	})
	svc := registry.Service{Name: "app", Type: registry.TypeProxy, Target: "http://127.0.0.1:9"}
	srv := httptest.NewServer(rt.policyAdmission(svc, nil, backend))
	defer srv.Close()
	defer close(testDone)
	go func() {
		resp, err := http.Get(srv.URL + "/stream")
		if err != nil {
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
	}()
	select {
	case <-serving:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not reach backend")
	}
	installFreeze(rt, now, "b5")
	start := time.Now()
	if ch := rt.revokePolicy(now); len(ch) != 1 {
		t.Fatalf("revoked %d tracked streams, want 1", len(ch))
	}
	select {
	case err := <-writeErr:
		var cause serverCancel
		if !errors.As(err, &cause) || !cause.revoked || cause.reason != callerpolicy.ReasonFrozen {
			t.Fatalf("write error %v, want the freeze revocation", err)
		}
		t.Logf("handler write failed %v after revoke", time.Since(start))
	case <-time.After(2 * time.Second):
		t.Fatal("handler still writing 2s after freeze")
	}
}

// TestFreezeReleasesAWriteBlockedOnAClientThatNeverReads: the handler is
// parked inside Write because the client stopped reading; only the write
// deadline the revocation sets can release it.
func TestFreezeReleasesAWriteBlockedOnAClientThatNeverReads(t *testing.T) {
	rt := newCallerRuntime()
	now := time.Date(2030, 3, 7, 0, 0, 0, 0, time.UTC)
	var writes atomic.Int64
	released := make(chan error, 1)
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 64<<10)
		for {
			if _, err := w.Write(chunk); err != nil {
				released <- err
				return
			}
			writes.Add(1)
		}
	})
	svc := registry.Service{Name: "app", Type: registry.TypeProxy, Target: "http://127.0.0.1:9"}
	srv := httptest.NewServer(rt.policyAdmission(svc, nil, backend))
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	// Socket buffers fill and Write blocks once the count stops moving.
	var last int64 = -1
	for deadline := time.Now().Add(5 * time.Second); ; {
		time.Sleep(100 * time.Millisecond)
		n := writes.Load()
		if n > 0 && n == last {
			break
		}
		last = n
		if time.Now().After(deadline) {
			t.Fatalf("handler never blocked (%d writes)", n)
		}
	}
	installFreeze(rt, now, "b6")
	rt.revokePolicy(now)
	select {
	case err := <-released:
		t.Logf("blocked write released with %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("write blocked on a non-reading client survived the freeze by 2s")
	}
}

func installFreeze(rt *callerRuntime, now time.Time, id string) {
	rt.policyMu.Lock()
	rt.policy = installedPolicy{blocks: []registry.Block{{
		ID: id, Kind: registry.BlockKindFreeze, Scope: registry.BlockScope{Apps: []string{"app"}},
		Reason: "pause", By: "o", Revision: 6, CreatedAt: now,
	}}}
	rt.policyMu.Unlock()
}

// TestRevocableWriterKeepsAnsweringOnTeardown: route and node teardown also
// cancel the request with a TSLink cause, and must still answer (their own
// 503 page), so the writer cuts only for a policy revocation.
func TestRevocableWriterKeepsAnsweringOnTeardown(t *testing.T) {
	for _, cause := range []error{errRouteClosed, errNodeClosed, context.Canceled} {
		ctx, cancel := context.WithCancelCause(context.Background())
		rec := httptest.NewRecorder()
		rw := newRevocableWriter(ctx, rec)
		cancel(cause)
		if _, err := rw.Write([]byte("page")); err != nil {
			t.Fatalf("%v: write failed: %v", cause, err)
		}
		rw.finish()
		if rec.Body.String() != "page" {
			t.Fatalf("%v: body %q", cause, rec.Body.String())
		}
	}
}

func TestRevocableWriterWriteFailsAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	rw := newRevocableWriter(ctx, httptest.NewRecorder())
	cancel(serverCancel{reason: callerpolicy.ReasonFrozen, revoked: true})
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
