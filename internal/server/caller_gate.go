package server

import (
	"context"
	"crypto/rand"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anydoor7/tslink/internal/accesslog"
	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/registry"
	"tailscale.com/client/tailscale/apitype"
)

// attestation is the identity of one request, from one fresh WhoIs. The
// caller gate, the identity headers, the access event, the limiter key and
// the connection registration all read this value; none looks identity up
// again or from a cache.
type attestation struct {
	who          *apitype.WhoIsResponse
	Login        string
	NodeStableID string
	NodeName     string
	Tags         []string
	Time         time.Time
	// cached marks an identity read from the node's IdentityResolver cache
	// rather than a fresh WhoIs: it decides node isolates and freezes, but
	// any tag isolate covering the app ends the entry, and it is never
	// reused for authorization.
	cached bool
}

func newAttestation(who *apitype.WhoIsResponse, now time.Time) *attestation {
	a := &attestation{who: who, Time: now}
	if who.UserProfile != nil {
		a.Login = who.UserProfile.LoginName
	}
	if who.Node != nil {
		a.NodeStableID = string(who.Node.StableID)
		a.NodeName = who.Node.ComputedName
		a.Tags = who.Node.Tags
	}
	return a
}

func (a *attestation) caller() callerpolicy.Caller {
	return callerpolicy.Caller{NodeID: a.NodeStableID, Tags: a.Tags}
}

// callerIdentity is what the caller gate decided about one request, carried
// in its context to the identity headers and the access event.
type callerIdentity struct {
	att       *attestation
	kind      string // accesslog.CallerKindPerson or CallerKindMachine
	rule      string // ordinal of the admitting rule; machine only
	requestID string
}

type callerIdentityKey struct{}

func requestCallerIdentity(ctx context.Context) *callerIdentity {
	id, _ := ctx.Value(callerIdentityKey{}).(*callerIdentity)
	return id
}

// callerRuntime is the daemon-wide caller-policy state: one limiter table
// set, one connection tracker and one installed registry-wide policy
// (blocks, deny list), shared by a service's own node and its gateway route
// so neither entry path doubles a quota or misses a block.
type callerRuntime struct {
	limiter  *callerpolicy.Limiter
	conns    *connTracker
	clock    clockHighwater
	upstream upstreamConns

	// policyMu orders admission against installation: every admission
	// point decides and registers under the read lock, the applier installs
	// under the write lock (policy_applier.go).
	policyMu sync.RWMutex
	policy   installedPolicy
	// applyMu makes the applier serial.
	applyMu sync.Mutex

	confirmMu     sync.Mutex
	confirmTarget *registry.Registry
	outstanding   []<-chan struct{}
	applied       uint64
	pending       uint64
	confirmKick   chan struct{}
	// closeWait is how long a confirmation waits for ended entries before
	// it publishes policy_close_pending (callerpolicy.ConnCloseWait).
	closeWait time.Duration
	// publish writes runtime.json after applied or pending changes.
	publish func()
	// appliedRevisionFn is registry.AppliedPolicyRevision.
	appliedRevisionFn func(string, *registry.Registry) (uint64, bool, error)

	// expire writes the durable expired latch (registry.TryExpireCallerRules).
	expire func(path string, now time.Time) (bool, error)

	mu          sync.Mutex
	latchFailed time.Time
	timer       *time.Timer
	deadline    time.Time
	// load reads the registry the deadline timer decides against.
	load func() (*registry.Registry, error)
	path string
}

func newCallerRuntime() *callerRuntime {
	return &callerRuntime{limiter: callerpolicy.NewLimiter(), conns: newConnTracker(), expire: registry.TryExpireCallerRules,
		confirmKick: make(chan struct{}, 1), closeWait: callerpolicy.ConnCloseWait, appliedRevisionFn: registry.AppliedPolicyRevision}
}

// callerRequest is the part of r a caller rule constrains.
func callerRequest(r *http.Request) callerpolicy.Request {
	return callerpolicy.Request{Method: r.Method, Path: r.URL.EscapedPath(), Upgrade: requestUpgrade(r)}
}

func requestUpgrade(r *http.Request) bool {
	if r.Header.Get("Upgrade") != "" {
		return true
	}
	for _, v := range r.Header.Values("Connection") {
		for _, token := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

// callerDenial answers a refusal of the caller gate on either entry path.
func callerDenial(w http.ResponseWriter, r *http.Request, reason string, retryAfter time.Duration) {
	accessDeny(r, reason)
	status, message := http.StatusForbidden, "You do not have access to this app"
	switch reason {
	case callerpolicy.ReasonPathNoncanonical:
		status, message = http.StatusBadRequest, "The request path is ambiguous"
	case callerpolicy.ReasonRateLimited, callerpolicy.ReasonConcurrencyLimited, callerpolicy.ReasonLimiterTableFull:
		status, message = http.StatusTooManyRequests, "Too many requests; retry later"
		w.Header().Set("Retry-After", strconv.Itoa(int((retryAfter+time.Second-1)/time.Second)))
	case callerpolicy.ReasonCallerRuleExpired:
		message = "Your access has expired"
	case "registry_unavailable":
		message = "Access policy is temporarily unavailable"
	}
	gatewayErrorPage(w, r, status, reason, message, "")
}

// callerGateInput is one request at an entry point that found its service
// in rules mode.
type callerGateInput struct {
	path string // registry.json
	svc  registry.Service
	who  *apitype.WhoIsResponse
	now  time.Time
	// reread returns the service after a latch write, or false when it is
	// gone or the registry is unreadable.
	reread func() (registry.Service, bool)
}

// callerGateResult is an admitted request. machine is false for a person,
// whose request continues through the entry point's people decision.
type callerGateResult struct {
	r       *http.Request
	done    func()
	machine bool
}

// gate enforces caller policy on a request to a service in rules mode, in
// the contract's order: attestation (in.who, already fresh), classification,
// rule, concurrency, rate. It answers a refusal itself and returns ok false.
// On admission the caller must defer result.done: it unregisters the
// request and returns its limiter slot however the request ends.
func (c *callerRuntime) gate(w http.ResponseWriter, r *http.Request, in callerGateInput) (callerGateResult, bool) {
	app := in.svc.Name
	svc := in.svc
	att := newAttestation(in.who, in.now)
	id := &callerIdentity{att: att, kind: accesslog.CallerKindPerson, requestID: rand.Text()}
	tracked := &trackedConn{service: app, att: att, req: callerRequest(r), gated: true}
	if callerpolicy.IsMachine(servicePolicy(svc), att.caller()) {
		id.kind, tracked.machine = accesslog.CallerKindMachine, true
	}
	// Every answer from here on, refusals included, is recorded with this
	// attestation and decision.
	accessCaller(r, id)
	if r.Method == http.MethodConnect || r.URL.IsAbs() || r.URL.Host != "" {
		callerDenial(w, r, callerpolicy.ReasonNoGrant, 0)
		return callerGateResult{}, false
	}
	if err := callerpolicy.CheckPath(r.URL.EscapedPath()); err != nil {
		callerDenial(w, r, callerpolicy.ReasonPathNoncanonical, 0)
		return callerGateResult{}, false
	}
	if tracked.machine {
		effective := c.clock.observe(in.now)
		verdict := callerpolicy.Evaluate(svc.Callers, att.caller(), tracked.req, effective)
		if verdict.Latch {
			if !c.latch(in.path, app, effective) {
				callerDenial(w, r, "registry_unavailable", 0)
				return callerGateResult{}, false
			}
			current, ok := in.reread()
			if !ok || current.CallerMode != callerpolicy.CallerModeRules {
				callerDenial(w, r, "registry_unavailable", 0)
				return callerGateResult{}, false
			}
			svc = current
			verdict = callerpolicy.Evaluate(svc.Callers, att.caller(), tracked.req, effective)
		}
		if verdict.Reason != "" {
			callerDenial(w, r, verdict.Reason, 0)
			return callerGateResult{}, false
		}
		slot, reason, wait := c.limiter.Acquire(app, att.NodeStableID, verdict.Limits, in.now)
		if reason != "" {
			callerDenial(w, r, reason, wait)
			return callerGateResult{}, false
		}
		tracked.slot = slot
		id.rule = callerpolicy.RuleOrdinal(verdict.Rule)
	}
	ctx, done := r.Context(), func() {}
	if entry := trackedFromContext(ctx); entry != nil {
		// The admission point registered this request; the gate adds what
		// it decided, and the entry's unregister returns the slot.
		c.conns.attach(entry, func(e *trackedConn) {
			e.att, e.machine, e.req, e.slot, e.gated = tracked.att, tracked.machine, tracked.req, tracked.slot, true
		})
	} else {
		ctx, done = c.conns.register(ctx, tracked)
	}
	ctx = context.WithValue(ctx, callerIdentityKey{}, id)
	return callerGateResult{r: r.WithContext(ctx), done: done, machine: tracked.machine}, true
}

// latchBackoff is how long a failed expiry latch write refuses further
// latch attempts: a caller retrying against an unlatched expired rule is
// refused without another registry read, lock attempt or log line.
const latchBackoff = time.Second

// latch writes the durable expired latch, reporting whether it is written.
func (c *callerRuntime) latch(path, app string, effective time.Time) bool {
	c.mu.Lock()
	failed := c.latchFailed
	c.mu.Unlock()
	if !failed.IsZero() && time.Since(failed) < latchBackoff {
		return false
	}
	if _, err := c.expire(path, effective); err != nil {
		slog.Warn("caller rule expiry latch not written; refusing requests that need it", "app", app, "error", err)
		c.mu.Lock()
		c.latchFailed = time.Now()
		c.mu.Unlock()
		return false
	}
	return true
}

func servicePolicy(svc registry.Service) callerpolicy.ServicePolicy {
	return callerpolicy.ServicePolicy{Callers: svc.Callers, Mode: svc.CallerMode, MachineNodes: svc.MachineNodes}
}

// revokeCallerRules ends the tracked requests of rules-mode services that
// their current caller policy no longer admits at effective. Each is classified again: a person whose node a rule
// or machine_nodes has since named is now a machine and must pass a rule. A
// service out of rules mode keeps them: only an owner's acknowledged widening
// gets there, and entering rules mode restarts the node and its route.
//
// An entry the caller gate has not decided yet is left to the gate, which
// reads the current registry itself.
func (c *callerRuntime) revokeCallerRules(reg *registry.Registry, effective time.Time) []<-chan struct{} {
	rules := map[string]registry.Service{}
	for _, svc := range reg.Services {
		if svc.CallerMode == callerpolicy.CallerModeRules {
			rules[svc.Name] = svc
		}
	}
	if len(rules) == 0 {
		return nil
	}
	return c.conns.revoke(func(t trackedConn) string {
		svc, ok := rules[t.service]
		if !ok || !t.gated || !callerpolicy.IsMachine(servicePolicy(svc), t.att.caller()) {
			return ""
		}
		return callerpolicy.Evaluate(svc.Callers, t.att.caller(), t.req, effective).Reason
	})
}

// armNextDeadline arms the timer for the next caller rule deadline of reg.
// A removed service's node or route is closing; its requests end with it.
func (c *callerRuntime) armNextDeadline(reg *registry.Registry, now time.Time) {
	var next *time.Time
	effective := c.clock.observe(now)
	for _, svc := range reg.Services {
		if svc.CallerMode != callerpolicy.CallerModeRules {
			continue
		}
		if d := callerpolicy.NextDeadline(svc.Callers, effective); d != nil && (next == nil || d.Before(*next)) {
			next = d
		}
	}
	c.arm(next, now)
}

// minDeadlineWait floors the deadline timer.
const minDeadlineWait = 10 * time.Millisecond

// arm schedules the deadline check. Go timers do not count time a machine
// spends asleep, so the periodic tick also checks the wall clock.
func (c *callerRuntime) arm(next *time.Time, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.deadline = time.Time{}
	if next == nil || c.load == nil {
		return
	}
	c.deadline = *next
	// Timed by the wall clock, not the highwater: while the clock is behind
	// the highwater, a deadline after it is still ahead in real time, and
	// timing it from the highwater would refire immediately until the wall
	// clock caught up.
	c.timer = time.AfterFunc(max(next.Sub(now), minDeadlineWait), c.deadlinePassed)
}

// tick is the periodic wall-clock check: it persists the highwater and runs
// a deadline the timers missed.
func (c *callerRuntime) tick(dir string, now time.Time) {
	effective := c.clock.observe(now)
	c.clock.persist(dir)
	c.mu.Lock()
	due := !c.deadline.IsZero() && !effective.Before(c.deadline)
	c.mu.Unlock()
	if due {
		c.deadlinePassed()
	}
}

func (c *callerRuntime) deadlinePassed() {
	c.mu.Lock()
	load, path := c.load, c.path
	c.mu.Unlock()
	if load == nil {
		return
	}
	now := serverNowFn()
	reg, err := load()
	if err != nil {
		slog.Warn("caller rule deadline check could not read the registry; retrying on the next tick", "error", err)
		return
	}
	c.applyPolicy(reg, now)
	if _, err := c.expire(path, c.clock.observe(now)); err != nil {
		// Enforcement does not wait for the latch: deadlines are decided
		// from the clock, and the next request that needs the latch writes it.
		slog.Warn("caller rule expiry latch not written", "error", err)
	}
}

// start loads the clock highwater before the first registry is applied and
// runs the periodic tick until ctx ends. The returned channel closes once
// the tick has stopped and persisted the highwater a last time.
func (c *callerRuntime) start(ctx context.Context, dir, registryPath string) <-chan struct{} {
	c.clock.load(dir)
	c.mu.Lock()
	c.path = registryPath
	c.load = func() (*registry.Registry, error) {
		reg, _, err := registry.SharedPreflight(registryPath)
		return reg, err
	}
	c.mu.Unlock()
	go c.confirmLoop(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(clockHighwaterInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				c.clock.persist(dir)
				c.arm(nil, time.Time{})
				return
			case <-ticker.C:
				c.tick(dir, serverNowFn())
			}
		}
	}()
	return done
}
