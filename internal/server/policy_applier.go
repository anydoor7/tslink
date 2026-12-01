package server

import (
	"context"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/registry"
	"tailscale.com/client/tailscale/apitype"
)

// installedPolicy is the registry-wide policy the admission points decide
// against: blocks and the upstream deny list. It changes only under the
// policy write lock, by the applier.
type installedPolicy struct {
	blocks []registry.Block
	deny   []int
}

func installedPolicyOf(reg *registry.Registry) installedPolicy {
	p := installedPolicy{blocks: slices.Clone(reg.Blocks)}
	if reg.Policy != nil {
		p.deny = slices.Clone(reg.Policy.UpstreamDenyPorts)
	}
	return p
}

func (p installedPolicy) denies(port int) bool {
	return port != 0 && slices.Contains(p.deny, port)
}

// decide is the policy verdict on one connection: "" admits it.
func (p installedPolicy) decide(c trackedConn, now time.Time) registry.BlockDecision {
	if p.denies(c.port) {
		return registry.BlockDecision{Reason: registry.CodeUpstreamPortDenied}
	}
	if c.att != nil && c.att.cached && p.tagIsolateCovers(c.service, now) {
		return registry.BlockDecision{Reason: callerpolicy.ReasonIsolated}
	}
	var caller *callerpolicy.Caller
	if c.att != nil {
		value := c.att.caller()
		caller = &value
	}
	return registry.DecideBlocks(p.blocks, c.service, caller, c.public, now)
}

// tagIsolateCovers reports an active tag isolate covering app: a cached
// identity's tags may be up to a cache TTL old, so it never decides one.
func (p installedPolicy) tagIsolateCovers(app string, now time.Time) bool {
	return slices.ContainsFunc(p.blocks, func(b registry.Block) bool {
		return b.Kind == registry.BlockKindIsolate && !strings.HasPrefix(b.Principal, callerpolicy.NodePrefix) && b.Active(now) && b.Covers(app)
	})
}

// admitIdentityAttempts bounds the WhoIs retries of one admission: a block
// installed between the WhoIs and the recheck needs at most one more.
const admitIdentityAttempts = 3

// admit is the policy check of every admission point. Under the policy read
// lock it decides c against the installed policy and registers it, so the
// applier, which installs under the write lock and then revokes what is
// tracked, never misses a connection admitted under the previous policy.
// A WhoIs an isolate needs is made outside the lock and the decision
// repeated. It returns the denial reason, or the registered context and
// the unregister function the caller must defer.
func (c *callerRuntime) admit(ctx context.Context, t *trackedConn) (context.Context, func(), registry.BlockDecision) {
	for attempt := 1; ; attempt++ {
		c.policyMu.RLock()
		d := c.policy.decide(*t, c.clock.observe(serverNowFn()))
		if d.NeedIdentity && t.identify != nil && attempt < admitIdentityAttempts {
			c.policyMu.RUnlock()
			if t.att = t.identify(ctx); t.att == nil {
				t.identify = nil
			}
			continue
		}
		if d.NeedIdentity {
			// No identity: an isolate in force might name this caller.
			d = registry.BlockDecision{Reason: callerpolicy.ReasonIsolated}
		}
		if d.Reason != "" {
			c.policyMu.RUnlock()
			return ctx, nil, d
		}
		ctx, done := c.conns.register(ctx, t)
		c.policyMu.RUnlock()
		return ctx, done, d
	}
}

// attestFromResolver records who opened a TCP entry so a later isolate
// decides it by that identity. It shares the node's IdentityResolver (cache
// and in-flight lookup) with the access log, so the connection costs no
// LocalAPI call beyond the one its access log makes. The caller runs it once
// the connection is proxying, never before the backend dial; until it lands
// an isolate covering the app ends the entry (no identity is fail-closed).
// The identity is marked cached: see attestation.cached.
func (c *callerRuntime) attestFromResolver(ctx context.Context, resolver *IdentityResolver, remote string) {
	if resolver == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, whoisTimeout)
	defer cancel()
	who := resolver.whoIs(ctx, remote)
	if who == nil || who.Node == nil || who.UserProfile == nil {
		return
	}
	c.trackAttestation(ctx, cachedAttestation(who))
}

func cachedAttestation(who *apitype.WhoIsResponse) *attestation {
	att := newAttestation(who, serverNowFn())
	att.cached = true
	return att
}

// revokePolicy ends every tracked connection the installed policy no longer
// admits. It uses the attestation captured at admission, not a fresh WhoIs.
func (c *callerRuntime) revokePolicy(now time.Time) []<-chan struct{} {
	c.policyMu.RLock()
	policy := c.policy
	c.policyMu.RUnlock()
	if len(policy.blocks) == 0 && len(policy.deny) == 0 {
		return nil
	}
	return c.conns.revoke(func(t trackedConn) string {
		d := policy.decide(t, now)
		if d.NeedIdentity && t.att == nil {
			return callerpolicy.ReasonIsolated
		}
		return d.Reason
	})
}

// applierRetry is how often the applier retries publishing a revision
// whose revision read found the registry lock busy.
const applierRetry = 100 * time.Millisecond

// applyPolicy is the single serial policy applier, run on every registry
// load and deadline. It installs reg's policy under the policy write lock,
// ends what the new policy (blocks, deny list, caller rules) no longer
// admits, closes upstream connections to denied ports, and hands what it
// ended to the confirmation loop, which publishes policy_applied_revision
// once all of it closed.
func (c *callerRuntime) applyPolicy(reg *registry.Registry, now time.Time) {
	c.applyMu.Lock()
	defer c.applyMu.Unlock()
	c.policyMu.Lock()
	c.policy = installedPolicyOf(reg)
	c.policyMu.Unlock()
	effective := c.clock.observe(now)
	ended := c.revokeCallerRules(reg, effective)
	ended = append(ended, c.revokePolicy(effective)...)
	c.upstream.closeDenied(c.policy.denies)
	c.armNextDeadline(reg, now)
	c.confirmMu.Lock()
	c.confirmTarget = reg
	c.outstanding = append(c.outstanding, ended...)
	c.confirmMu.Unlock()
	select {
	case c.confirmKick <- struct{}{}:
	default:
	}
}

// AppliedRevisions reports what the daemon publishes in runtime.json.
func (c *callerRuntime) appliedRevisions() (applied, pending uint64) {
	c.confirmMu.Lock()
	defer c.confirmMu.Unlock()
	return c.applied, c.pending
}

// confirmLoop publishes policy_applied_revision for the latest applied
// registry once every connection any apply ended has unregistered. While
// some are open after ConnCloseWait it publishes policy_close_pending and
// keeps waiting; the revision is read under the registry lock and only
// while the stored policy is still the applied one (a newer write triggers
// another apply).
func (c *callerRuntime) confirmLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.confirmKick:
		}
		for c.confirmOnce(ctx) {
		}
	}
}

// confirmOnce runs one confirmation step and reports whether to repeat it.
func (c *callerRuntime) confirmOnce(ctx context.Context) bool {
	c.confirmMu.Lock()
	target := c.confirmTarget
	waiting := slices.Clone(c.outstanding)
	c.confirmMu.Unlock()
	if target == nil {
		return false
	}
	closed := waitClosed(ctx, waiting, c.closeWait)
	if ctx.Err() != nil {
		return false
	}
	revision, ok, err := c.appliedRevisionFn(c.path, target)
	if err != nil {
		slog.Warn("policy revision unreadable; not confirming the applied policy", "error", err)
		return c.retryAfter(ctx, time.Second)
	}
	if !ok {
		// The lock is busy or a newer write is stored: a newer apply follows.
		return c.retryAfter(ctx, applierRetry)
	}
	c.confirmMu.Lock()
	if c.confirmTarget != target {
		c.confirmMu.Unlock()
		return true
	}
	changed := false
	if closed {
		c.outstanding = slices.DeleteFunc(c.outstanding, isClosed)
		if len(c.outstanding) == 0 {
			if revision > c.applied {
				c.applied, changed = revision, true
			}
			if c.pending != 0 && c.pending <= c.applied {
				c.pending, changed = 0, true
			}
			c.confirmTarget = nil
		}
	} else if revision > c.applied && revision != c.pending {
		c.pending, changed = revision, true
	}
	repeat := c.confirmTarget != nil
	c.confirmMu.Unlock()
	if changed && c.publish != nil {
		c.publish()
	}
	return repeat
}

func (c *callerRuntime) retryAfter(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// waitClosed waits up to limit for every channel to close.
func waitClosed(ctx context.Context, chans []<-chan struct{}, limit time.Duration) bool {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for _, ch := range chans {
		select {
		case <-ch:
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// deniesUpstream reports whether the installed deny list refuses the port
// svc dials; a nil runtime denies nothing.
func (c *callerRuntime) deniesUpstream(svc registry.Service) bool {
	if c == nil {
		return false
	}
	port := serviceUpstreamPort(svc)
	c.policyMu.RLock()
	defer c.policyMu.RUnlock()
	return c.policy.denies(port)
}

// errUpstreamPortDenied refuses a dial to a port policy.upstream_deny_ports
// lists, on every upstream path.
type errUpstreamPortDenied struct{ port int }

func (e errUpstreamPortDenied) Error() string {
	return "upstream port " + strconv.Itoa(e.port) + " is refused by policy.upstream_deny_ports"
}

// UpstreamDialer dials a service's upstream.
type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// guardDial wraps every upstream dial path (proxy targets, tcp targets,
// remote upstreams, health probes): a port the installed deny list refuses
// is never dialed, and every connection it makes is tracked so the applier
// closes it, pooled or active, when its port becomes denied.
func (c *callerRuntime) guardDial(dial dialFunc) dialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		port := addressPort(address)
		c.policyMu.RLock()
		denied := c.policy.denies(port)
		c.policyMu.RUnlock()
		if denied {
			return nil, errUpstreamPortDenied{port}
		}
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		tracked := c.upstream.track(conn, port)
		// A deny list installed while dialing: the applier's closeDenied
		// runs after the install, so either it sees this tracked
		// connection or this recheck sees the new list.
		c.policyMu.RLock()
		denied = c.policy.denies(port)
		c.policyMu.RUnlock()
		if denied {
			_ = tracked.Close()
			return nil, errUpstreamPortDenied{port}
		}
		return tracked, nil
	}
}

// guardedDialer adapts guardDial to the dialer interfaces of the proxy and
// the health probes.
type guardedDialer struct{ dial dialFunc }

func (d guardedDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return d.dial(ctx, network, address)
}

func (c *callerRuntime) guardDialer(inner UpstreamDialer) UpstreamDialer {
	return guardedDialer{c.guardDial(inner.DialContext)}
}

func addressPort(address string) int {
	_, p, err := net.SplitHostPort(address)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(p)
	return n
}

// upstreamConns tracks every upstream connection the guarded dialers made.
type upstreamConns struct {
	mu    sync.Mutex
	conns map[*trackedUpstream]struct{}
}

type trackedUpstream struct {
	net.Conn
	port  int
	owner *upstreamConns
	once  sync.Once
}

func (u *trackedUpstream) Close() error {
	u.once.Do(func() {
		u.owner.mu.Lock()
		delete(u.owner.conns, u)
		u.owner.mu.Unlock()
	})
	return u.Conn.Close()
}

// CloseWrite keeps half-close available to the TCP proxy.
func (u *trackedUpstream) CloseWrite() error {
	if h, ok := u.Conn.(interface{ CloseWrite() error }); ok {
		return h.CloseWrite()
	}
	return nil
}

func (u *upstreamConns) track(conn net.Conn, port int) net.Conn {
	t := &trackedUpstream{Conn: conn, port: port, owner: u}
	u.mu.Lock()
	if u.conns == nil {
		u.conns = map[*trackedUpstream]struct{}{}
	}
	u.conns[t] = struct{}{}
	u.mu.Unlock()
	return t
}

// closeDenied closes every tracked upstream connection to a denied port:
// idle pooled ones are dropped by their transport, active ones end their
// request or stream.
func (u *upstreamConns) closeDenied(denied func(int) bool) {
	u.mu.Lock()
	var victims []*trackedUpstream
	for t := range u.conns {
		if denied(t.port) {
			victims = append(victims, t)
		}
	}
	u.mu.Unlock()
	for _, t := range victims {
		_ = t.Close()
	}
}
