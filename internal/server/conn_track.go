package server

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/anydoor7/tslink/internal/callerpolicy"
)

// connTracker registers every admitted request on a caller-policy service
// for as long as it runs: a plain request until its handler returns, an SSE
// stream until it ends, and a WebSocket or other upgrade until the proxied
// connection closes (the reverse proxy serves an upgrade inside the handler).
// HTTP/1 and HTTP/2 requests take the same path. Each entry carries the
// request's attestation so a policy change can decide it again without a new
// WhoIs, and a cancel that ends it with a TSLink cause.
//
// Unregistering is the single release path: the limiter slot an entry holds
// is returned there, whatever ended the request.
type connTracker struct {
	mu      sync.Mutex
	next    uint64
	entries map[uint64]*trackedConn
	// peak is the highwater of concurrently tracked entries since start.
	peak atomic.Int64
}

type trackedConn struct {
	service string
	att     *attestation
	machine bool
	req     callerpolicy.Request
	cancel  context.CancelCauseFunc
	slot    *callerpolicy.Admission
}

func newConnTracker() *connTracker { return &connTracker{entries: map[uint64]*trackedConn{}} }

// register tracks one admitted request and returns its context, canceled
// when TSLink revokes it, and the unregister function the caller must defer.
func (t *connTracker) register(ctx context.Context, c *trackedConn) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	c.cancel = cancel
	t.mu.Lock()
	t.next++
	id := t.next
	t.entries[id] = c
	if n := int64(len(t.entries)); n > t.peak.Load() {
		t.peak.Store(n)
	}
	t.mu.Unlock()
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			t.mu.Lock()
			delete(t.entries, id)
			t.mu.Unlock()
			c.slot.Release()
			cancel(nil)
		})
	}
}

// revoke cancels every entry of service that decide no longer admits;
// decide returns the denial reason, or "" to keep the entry. Entries are
// copied out first so deciding never blocks registration. It returns how
// many entries it ended.
func (t *connTracker) revoke(service string, decide func(*trackedConn) string) int {
	t.mu.Lock()
	var candidates []*trackedConn
	for _, c := range t.entries {
		if c.service == service {
			candidates = append(candidates, c)
		}
	}
	t.mu.Unlock()
	ended := 0
	for _, c := range candidates {
		if reason := decide(c); reason != "" {
			c.cancel(serverCancel{reason})
			ended++
		}
	}
	return ended
}

// active reports the tracked entries of service.
func (t *connTracker) active(service string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, c := range t.entries {
		if c.service == service {
			n++
		}
	}
	return n
}
