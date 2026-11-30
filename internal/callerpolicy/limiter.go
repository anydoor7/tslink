package callerpolicy

import (
	"math"
	"sync"
	"time"
)

// Limiter holds the in-memory token buckets and concurrency counts of
// machine callers, keyed by (service or pool, node StableID) and never by
// rule. State is lost on restart. Each scope's table is bounded by
// LimiterTableCapacity; a full table refuses new keys rather than resetting
// an active caller's quota.
type Limiter struct {
	mu     sync.Mutex
	tables map[string]map[string]*bucket
}

type bucket struct {
	tokens float64
	last   time.Time
	active int
	// limits are the bounds of the key's latest admission; eviction judges
	// fullness by them, not by another caller's.
	limits Limits
}

// NewLimiter returns an empty limiter.
func NewLimiter() *Limiter { return &Limiter{tables: map[string]map[string]*bucket{}} }

// Admission is a granted limiter slot. Release returns the concurrency slot;
// it is idempotent and safe to defer on every exit path.
type Admission struct {
	l     *Limiter
	scope string
	node  string
	once  sync.Once
}

// Release returns the slot. A nil admission is a no-op.
func (a *Admission) Release() {
	if a == nil {
		return
	}
	a.once.Do(func() {
		a.l.mu.Lock()
		defer a.l.mu.Unlock()
		if b := a.l.tables[a.scope][a.node]; b != nil && b.active > 0 {
			b.active--
		}
	})
}

// Acquire admits one request or stream under limits: concurrency is checked
// before rate, as the evaluation order requires. A denial returns the reason
// and how long the caller should wait.
func (l *Limiter) Acquire(scope, node string, limits Limits, now time.Time) (*Admission, string, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	table := l.tables[scope]
	if table == nil {
		table = map[string]*bucket{}
		l.tables[scope] = table
	}
	b := table[node]
	if b == nil {
		if len(table) >= LimiterTableCapacity && !evictIdle(table, now) {
			return nil, ReasonLimiterTableFull, time.Second
		}
		b = &bucket{tokens: float64(limits.Burst), last: now}
		table[node] = b
	}
	if b.limits.Rate.Count == 0 && limits.Rate.Count > 0 {
		// A rate newly applied to a known key starts with a full bucket, as a
		// new key does.
		b.tokens, b.last = float64(limits.Burst), now
	}
	b.limits = limits
	if b.active >= limits.MaxConcurrent {
		return nil, ReasonConcurrencyLimited, time.Second
	}
	if limits.Rate.Count > 0 {
		refill(b, limits, now)
		if b.tokens < 1 {
			wait := time.Duration((1 - b.tokens) / limits.Rate.perSecond() * float64(time.Second))
			return nil, ReasonRateLimited, max(time.Second, wait)
		}
		b.tokens--
	}
	b.active++
	return &Admission{l: l, scope: scope, node: node}, "", 0
}

func refill(b *bucket, limits Limits, now time.Time) {
	if elapsed := now.Sub(b.last); elapsed > 0 {
		b.tokens += elapsed.Seconds() * limits.Rate.perSecond()
		b.last = now
	}
	b.tokens = math.Min(b.tokens, float64(limits.Burst))
}

// evictIdle drops one key with no active request whose bucket is full again,
// the only state that forgetting cannot widen. It runs only on a full table.
func evictIdle(table map[string]*bucket, now time.Time) bool {
	for node, b := range table {
		if b.active > 0 {
			continue
		}
		if b.limits.Rate.Count > 0 {
			refill(b, b.limits, now)
			if b.tokens < float64(b.limits.Burst) {
				continue
			}
		}
		delete(table, node)
		return true
	}
	return false
}

// Active reports the in-flight count of one key, for status and tests.
func (l *Limiter) Active(scope, node string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if b := l.tables[scope][node]; b != nil {
		return b.active
	}
	return 0
}

// Keys reports how many keys a scope holds.
func (l *Limiter) Keys(scope string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.tables[scope])
}
