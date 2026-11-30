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
// set and one connection tracker, shared by a service's own node and its
// gateway route so neither entry path doubles a quota.
type callerRuntime struct {
	limiter *callerpolicy.Limiter
	conns   *connTracker
	clock   clockHighwater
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
	return &callerRuntime{limiter: callerpolicy.NewLimiter(), conns: newConnTracker(), expire: registry.TryExpireCallerRules}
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
	tracked := &trackedConn{service: app, att: att, req: callerRequest(r)}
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
	ctx, done := c.conns.register(r.Context(), tracked)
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

// revokeService ends the tracked requests of svc that its current policy no
// longer admits at now. Each is classified again: a person whose node a rule
// or machine_nodes has since named is now a machine and must pass a rule. A
// service out of rules mode keeps them: only an owner's acknowledged widening
// gets there, and entering rules mode restarts the node and its route.
func (c *callerRuntime) revokeService(svc registry.Service, now time.Time) int {
	if svc.CallerMode != callerpolicy.CallerModeRules {
		return 0
	}
	effective := c.clock.observe(now)
	policy := servicePolicy(svc)
	return c.conns.revoke(svc.Name, func(t *trackedConn) string {
		if !callerpolicy.IsMachine(policy, t.att.caller()) {
			return ""
		}
		return callerpolicy.Evaluate(svc.Callers, t.att.caller(), t.req, effective).Reason
	})
}

// apply decides every tracked request against reg and arms the timer for
// the next rule deadline. The daemon calls it after each registry load and
// when a deadline passes.
func (c *callerRuntime) apply(reg *registry.Registry, now time.Time) {
	// A removed service's node or route is closing; its requests end with it.
	var next *time.Time
	effective := c.clock.observe(now)
	for _, svc := range reg.Services {
		c.revokeService(svc, now)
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
	c.apply(reg, now)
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
