package server

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/anydoor7/tslink/internal/callerpolicy"
)

// connTracker registers every admitted connection of every service for as
// long as it runs: an HTTP/1 request or HTTP/2 stream until its handler
// returns, an SSE stream until it ends, a WebSocket or other upgrade until
// the proxied connection closes (the reverse proxy serves an upgrade inside
// the handler), and a TCP service connection until both directions close.
// Each entry carries what the policy applier decides it on without a new
// request: the attestation of the WhoIs that admitted it (when one was
// made), the upstream port it dials, and a cancel that ends it with a TSLink
// cause.
//
// Unregistering is the single release path: the limiter slot an entry holds
// is returned there, and its closed channel tells the applier it is gone.
type connTracker struct {
	mu      sync.Mutex
	next    uint64
	entries map[uint64]*trackedConn
	// peak is the highwater of concurrently tracked entries since start.
	peak atomic.Int64
}

type trackedConn struct {
	service string
	// public marks a Funnel visitor, who has no tailnet identity: an isolate
	// never matches it, a freeze does.
	public bool
	// port is the upstream port the service dials; 0 for a file share.
	port int
	// identify makes a fresh WhoIs of the entry's caller, for an entry
	// admitted while no isolate needed its identity; nil when none can be
	// made.
	identify func(context.Context) *attestation

	// The fields below may be set after registration, under the tracker
	// lock (connTracker.attach).
	att *attestation
	// gated is set once the caller gate decided the entry; machine, req
	// and slot are its decision.
	gated   bool
	machine bool
	req     callerpolicy.Request
	slot    *callerpolicy.Admission

	cancel context.CancelCauseFunc
	closed chan struct{}
}

type trackedConnKey struct{}

// trackedFromContext is the entry an admission point registered for the
// request in ctx, or nil.
func trackedFromContext(ctx context.Context) *trackedConn {
	c, _ := ctx.Value(trackedConnKey{}).(*trackedConn)
	return c
}

func newConnTracker() *connTracker { return &connTracker{entries: map[uint64]*trackedConn{}} }

// register tracks one admitted connection and returns its context, canceled
// when TSLink revokes it and carrying the entry, and the unregister function
// the caller must defer.
func (t *connTracker) register(ctx context.Context, c *trackedConn) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	c.cancel = cancel
	c.closed = make(chan struct{})
	t.mu.Lock()
	t.next++
	id := t.next
	t.entries[id] = c
	if n := int64(len(t.entries)); n > t.peak.Load() {
		t.peak.Store(n)
	}
	t.mu.Unlock()
	var once sync.Once
	return context.WithValue(ctx, trackedConnKey{}, c), func() {
		once.Do(func() {
			t.mu.Lock()
			delete(t.entries, id)
			slot := c.slot
			t.mu.Unlock()
			slot.Release()
			cancel(nil)
			close(c.closed)
		})
	}
}

// attach updates a registered entry with what a later check learned about
// it: the caller gate's attestation, classification and limiter slot.
func (t *connTracker) attach(c *trackedConn, update func(*trackedConn)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	update(c)
}

// revoke cancels every entry decide no longer admits; decide sees a copy of
// the entry taken under the lock and returns the denial reason, or "" to
// keep it. Deciding runs outside the lock so it never blocks registration.
// It returns the closed channels of the entries it ended.
func (t *connTracker) revoke(decide func(trackedConn) string) []<-chan struct{} {
	type candidate struct {
		entry *trackedConn
		view  trackedConn
	}
	t.mu.Lock()
	candidates := make([]candidate, 0, len(t.entries))
	for _, c := range t.entries {
		candidates = append(candidates, candidate{c, *c})
	}
	t.mu.Unlock()
	var ended []<-chan struct{}
	for _, c := range candidates {
		if reason := decide(c.view); reason != "" {
			c.entry.cancel(serverCancel{reason: reason, revoked: true})
			ended = append(ended, c.entry.closed)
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
