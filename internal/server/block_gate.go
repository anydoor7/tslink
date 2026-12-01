package server

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/registry"
	"tailscale.com/client/tailscale/apitype"
)

// policyDenial answers a request the installed policy refuses. The page
// names no block, reason text or port.
func policyDenial(w http.ResponseWriter, r *http.Request, reason string) {
	accessDeny(r, reason)
	message := "You do not have access to this app"
	switch reason {
	case callerpolicy.ReasonFrozen:
		message = "This app is paused by its owner"
	case registry.CodeUpstreamPortDenied:
		gatewayErrorPage(w, r, http.StatusBadGateway, reason, "This app's upstream is refused by policy", "")
		return
	}
	gatewayErrorPage(w, r, http.StatusForbidden, reason, message, "")
}

// whoisTimeout bounds one admission-time WhoIs.
const whoisTimeout = 5 * time.Second

// whoisIdentify returns an identify function making a fresh WhoIs of
// remote through provide, for an isolate that needs the caller's identity.
func whoisIdentify(provide func() (*LocalClient, error), remote string) func(context.Context) *attestation {
	if provide == nil {
		return nil
	}
	return func(ctx context.Context) *attestation {
		lc, err := provide()
		if err != nil || lc == nil {
			return nil
		}
		ctx, cancel := context.WithTimeout(ctx, whoisTimeout)
		defer cancel()
		who, err := lc.WhoIs(ctx, remote)
		if err != nil || who == nil || who.Node == nil {
			return nil
		}
		return newAttestation(who, serverNowFn())
	}
}

// policyAdmission is the HTTP admission point of an app node: blocks and
// the deny list are decided, and the request registered, before any other
// access check. A later check that makes a fresh WhoIs records its
// attestation on the entry (trackAttestation).
func (c *callerRuntime) policyAdmission(svc registry.Service, provide func() (*LocalClient, error), next http.Handler) http.Handler {
	port := serviceUpstreamPort(svc)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		public, _ := r.Context().Value(accessFunnelKey{}).(bool)
		entry := &trackedConn{service: svc.Name, public: public, port: port}
		if !public {
			entry.identify = whoisIdentify(provide, r.RemoteAddr)
		}
		c.serveAdmitted(w, r, entry, next)
	})
}

// serveAdmitted admits entry for r and serves it with next, or answers the
// refusal.
func (c *callerRuntime) serveAdmitted(w http.ResponseWriter, r *http.Request, entry *trackedConn, next http.Handler) {
	ctx, done, d := c.admit(r.Context(), entry)
	if d.Reason != "" {
		policyDenial(w, r, d.Reason)
		return
	}
	rw := newRevocableWriter(ctx, w)
	defer done()
	defer rw.finish()
	next.ServeHTTP(rw, r.WithContext(ctx))
}

// admissionWhois reuses the WhoIs captured at policy admission for a later
// gate that would otherwise identify the caller again.
func admissionWhois(ctx context.Context) (*apitype.WhoIsResponse, bool) {
	if entry := trackedFromContext(ctx); entry != nil && entry.att != nil && !entry.att.cached && entry.att.who != nil {
		return entry.att.who, true
	}
	return nil, false
}

// trackAttestation records a fresh WhoIs made after admission on the
// request's entry, so a later isolate decides it by the identity it was
// admitted with even if its tags change.
func (c *callerRuntime) trackAttestation(ctx context.Context, att *attestation) {
	if entry := trackedFromContext(ctx); entry != nil {
		c.conns.attach(entry, func(e *trackedConn) {
			if e.att == nil {
				e.att = att
			}
		})
	}
}

// serviceUpstreamPort is the port svc dials, for the deny-list decision of
// its tracked connections.
func serviceUpstreamPort(svc registry.Service) int {
	if svc.Type == registry.TypeFile {
		return 0
	}
	port, _ := registry.ServiceUpstreamPort(svc)
	return port
}

// revocableWriter ends a response the policy revoked: once its context is
// canceled with a revocation cause every write fails, and a write blocked on a slow client is
// released by an immediate write deadline. It unwraps for
// http.ResponseController, so flushing, hijacking and deadlines still reach
// the server's writer.
type revocableWriter struct {
	http.ResponseWriter
	ctx  context.Context
	stop func() bool

	mu       sync.Mutex
	finished bool
}

func newRevocableWriter(ctx context.Context, w http.ResponseWriter) *revocableWriter {
	rw := &revocableWriter{ResponseWriter: w, ctx: ctx}
	rw.stop = context.AfterFunc(ctx, func() {
		rw.mu.Lock()
		defer rw.mu.Unlock()
		if revokedByPolicy(ctx) && !rw.finished {
			_ = http.NewResponseController(rw.ResponseWriter).SetWriteDeadline(time.Now())
		}
	})
	return rw
}

func (rw *revocableWriter) Write(p []byte) (int, error) {
	if revokedByPolicy(rw.ctx) {
		return 0, context.Cause(rw.ctx)
	}
	return rw.ResponseWriter.Write(p)
}

func (rw *revocableWriter) Unwrap() http.ResponseWriter { return rw.ResponseWriter }

// finish runs before the handler returns: the writer is not touched after.
func (rw *revocableWriter) finish() {
	rw.stop()
	rw.mu.Lock()
	rw.finished = true
	rw.mu.Unlock()
}

// revokedByPolicy is true only when the policy applier revoked the entry.
func revokedByPolicy(ctx context.Context) bool {
	c, ok := serverCause(ctx)
	return ok && c.revoked
}
