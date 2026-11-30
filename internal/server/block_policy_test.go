package server

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/registry"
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