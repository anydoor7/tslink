package server

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anydoor7/tslink/internal/registry"
	"github.com/fsnotify/fsnotify"
)

type guestFlight struct {
	gate   *guestGate
	id     string
	expiry time.Time
	cancel context.CancelCauseFunc
	mu     sync.Mutex
	conn   net.Conn
	ended  bool
	timer  *time.Timer
}

type guestFlightKey struct{}

// A grant-ended request is an authorization failure, not an offline backend.
// Require both a canceled transport and our ended flight; ordinary upstream
// failures and client-only cancellation retain the proxy's error handling.
// A flight the gate ended because its node is stopping is not a denial: the
// proxy records it as TSLink's own cancellation.
func denyGuestProxyCancellation(w http.ResponseWriter, r *http.Request, err error) bool {
	flight, _ := r.Context().Value(guestFlightKey{}).(*guestFlight)
	if flight == nil || !errors.Is(err, context.Canceled) {
		return false
	}
	if _, ok := serverCause(r.Context()); ok {
		return false
	}
	flight.mu.Lock()
	ended := flight.ended
	flight.mu.Unlock()
	if !ended {
		return false
	}
	g := flight.gate
	_, reason := g.grantState(func() (registry.GuestView, string) {
		return registry.CheckGuest(g.path, g.svc.Name, flight.id, g.now(), false, false)
	})
	if reason == "allowed" {
		// A monitor read can end a flight on temporary registry unavailability.
		// Preserve that retryable denial even if the registry has recovered.
		reason = "unavailable"
	}
	g.deny(w, r, flight.id, reason, g.now())
	return true
}

// end ends the flight because its grant ended or can no longer be checked.
func (f *guestFlight) end() { f.endCause(nil) }

// endCause ends the flight with cause on its request context; errNodeClosed
// marks the node stopping rather than the grant ending. The first end wins.
func (f *guestFlight) endCause(cause error) {
	f.mu.Lock()
	f.ended = true
	conn := f.conn
	f.mu.Unlock()
	// Cancel before release, whose own cancel carries no cause.
	f.cancel(cause)
	if f.gate != nil {
		f.gate.release(f)
	}
	if conn != nil {
		_ = conn.Close()
	}
}

func (g *guestGate) observe(grants []registry.GuestGrant) {
	g.mu.Lock()
	flights := make([]*guestFlight, 0, len(g.flights))
	for flight := range g.flights {
		flights = append(flights, flight)
	}
	g.mu.Unlock()
	g.observeFlights(grants, flights)
}

func (g *guestGate) observeFlights(grants []registry.GuestGrant, flights []*guestFlight) {
	live := make(map[string]registry.GuestGrant, len(grants))
	for _, grant := range grants {
		live[grant.ID] = grant
	}
	at := g.now()
	for _, flight := range flights {
		grant, ok := live[flight.id]
		if !ok || grant.App != g.svc.Name || grant.Revoked || grant.Expired || !at.Before(grant.ExpiresAt) {
			flight.end()
		}
	}
}

func (g *guestGate) flightsWakeChanLocked() chan struct{} {
	if g.flightsWake == nil {
		g.flightsWake = make(chan struct{}, 1)
	}
	return g.flightsWake
}

func (g *guestGate) notifyFlightsLocked() {
	ch := g.flightsWakeChanLocked()
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (g *guestGate) monitor(watcher *fsnotify.Watcher) {
	defer close(g.done)
	var events <-chan fsnotify.Event
	var errors <-chan error
	if watcher != nil {
		defer watcher.Close()
		events = watcher.Events
		errors = watcher.Errors
	}
	// Run the short fallback ticker only while at least one guest flight is
	// active (observing injected-clock expiry and missed fsnotify events).
	// Idle gates with zero active flights hold no 50ms ticker.
	var tick *time.Ticker
	var tickC <-chan time.Time
	syncTicker := func(active bool) {
		if active && tick == nil {
			tick = time.NewTicker(50 * time.Millisecond)
			tickC = tick.C
		} else if !active && tick != nil {
			tick.Stop()
			tick = nil
			tickC = nil
		}
	}
	defer func() { syncTicker(false) }()

	g.mu.Lock()
	wake := g.flightsWakeChanLocked()
	hasFlights := len(g.flights) > 0
	g.mu.Unlock()
	syncTicker(hasFlights)

	flush := time.NewTicker(30 * time.Second)
	defer flush.Stop()
	var flushRetry *time.Timer
	var flushRetryC <-chan time.Time
	defer func() {
		if flushRetry != nil {
			flushRetry.Stop()
		}
	}()
	flushPending := false
	for {
		select {
		case <-g.stop:
			return
		case <-wake:
			g.mu.Lock()
			active := len(g.flights) > 0
			g.mu.Unlock()
			syncTicker(active)
			continue
		case <-flush.C:
			flushPending = true
		case <-flushRetryC:
			flushRetry, flushRetryC = nil, nil
		case event, ok := <-events:
			if !ok {
				events = nil
			} else if filepath.Clean(event.Name) != filepath.Clean(g.path) {
				continue
			} else {
				flushPending = true
			}
		case _, ok := <-errors:
			if !ok {
				errors = nil
			}
		case <-tickC:
			g.pollTicks.Add(1)
		}
		if flushPending {
			if err := registry.FlushGuestCounters(g.path); err == nil {
				flushPending = false
			} else if flushRetry == nil {
				flushRetry = time.NewTimer(250 * time.Millisecond)
				flushRetryC = flushRetry.C
			}
		}
		g.mu.Lock()
		flights := make([]*guestFlight, 0, len(g.flights))
		for f := range g.flights {
			flights = append(flights, f)
		}
		g.mu.Unlock()
		syncTicker(len(flights) > 0)
		if len(flights) == 0 {
			continue
		}
		grants, err := registry.ReadGuestGrants(g.path, g.svc.Name, g.now())
		if err != nil {
			for _, f := range flights {
				f.end()
			}
		} else {
			g.observeFlights(grants, flights)
		}
	}
}

// Expiry checks may commit a registry latch and its audit receipt even after a
// hijacked socket closes. Join those operations before shutdown releases state.
func (g *guestGate) grantState(read func() (registry.GuestView, string)) (registry.GuestView, string) {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return registry.GuestView{}, "unavailable"
	}
	g.stateReads.Add(1)
	g.mu.Unlock()
	defer g.stateReads.Done()
	return read()
}

func (g *guestGate) Close() error {
	g.closeOnce.Do(func() {
		close(g.stop)
		g.unsubscribe()
		g.mu.Lock()
		g.closed = true
		flights := make([]*guestFlight, 0, len(g.flights))
		for f := range g.flights {
			flights = append(flights, f)
		}
		g.mu.Unlock()
		for _, f := range flights {
			f.endCause(errNodeClosed)
		}
		<-g.done
		g.stateReads.Wait()
	})
	return registry.FlushGuestCounters(g.path)
}

func (g *guestGate) release(flight *guestFlight) {
	flight.mu.Lock()
	timer := flight.timer
	flight.mu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	g.mu.Lock()
	delete(g.flights, flight)
	if len(g.flights) == 0 {
		g.notifyFlightsLocked()
	}
	g.mu.Unlock()
	flight.cancel(nil)
}

func (g *guestGate) serveApp(w http.ResponseWriter, r *http.Request, view registry.GuestView) {
	ctx, cancel := context.WithCancelCause(r.Context())
	flight := &guestFlight{gate: g, id: view.ID, expiry: view.ExpiresAt, cancel: cancel}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		cancel(nil)
		g.deny(w, r, view.ID, "unavailable", g.now())
		return
	}
	g.flights[flight] = struct{}{}
	if len(g.flights) == 1 {
		g.notifyFlightsLocked()
	}
	g.mu.Unlock()
	returned := false
	defer func() {
		flight.mu.Lock()
		handedOff := returned && flight.conn != nil && !flight.ended
		flight.mu.Unlock()
		if !handedOff {
			flight.end()
		}
		// The node stopping cut a response already started. The cause is on
		// the flight's context, which the access middleware does not see.
		if !returned {
			if cause, ok := serverCause(ctx); ok {
				accessServerCanceled(r, cause.reason)
			}
		}
		// Panics, including http.ErrAbortHandler, propagate through this defer.
	}()
	// Register before the final state check so no commit can miss this flight.
	_, reason := g.grantState(func() (registry.GuestView, string) {
		return registry.CheckGuest(g.path, g.svc.Name, view.ID, g.now(), false, false)
	})
	if reason != "allowed" {
		flight.end()
		g.deny(w, r, view.ID, reason, g.now())
	} else {
		flight.mu.Lock()
		if !flight.ended {
			flight.timer = time.AfterFunc(view.ExpiresAt.Sub(g.now()), func() {
				// Persist the expiry latch as well as ending the existing connection.
				_, _ = g.grantState(func() (registry.GuestView, string) {
					return registry.CheckGuest(g.path, g.svc.Name, view.ID, g.now(), false, false)
				})
				flight.end()
			})
		}
		flight.mu.Unlock()
		ctx = context.WithValue(ctx, guestFlightKey{}, flight)
		g.app.ServeHTTP(&guestResponse{ResponseWriter: w, gate: g, flight: flight}, stripGuestSecrets(r.WithContext(ctx)))
	}
	returned = true
}

type guestResponse struct {
	http.ResponseWriter
	gate      *guestGate
	flight    *guestFlight
	streaming atomic.Bool
}

func (w *guestResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *guestResponse) WriteHeader(status int) {
	if strings.HasPrefix(strings.ToLower(w.Header().Get("Content-Type")), "text/event-stream") {
		w.streaming.Store(true)
	}
	w.ResponseWriter.WriteHeader(status)
}
func (w *guestResponse) Write(data []byte) (int, error) {
	if w.streaming.Load() {
		if !w.authorized() {
			return 0, context.Canceled
		}
	}
	return w.ResponseWriter.Write(data)
}
func (w *guestResponse) authorized() bool {
	_, reason := w.gate.grantState(func() (registry.GuestView, string) {
		return registry.CheckGuest(w.gate.path, w.gate.svc.Name, w.flight.id, w.gate.now(), false, false)
	})
	if reason != "allowed" {
		// A closed gate means the node is stopping. A concurrent write or read
		// can get here before Close reaches this flight; the first cancel cause
		// wins, so end it with the node cause rather than as a grant ending.
		w.gate.mu.Lock()
		closed := w.gate.closed
		w.gate.mu.Unlock()
		if closed {
			w.flight.endCause(errNodeClosed)
		} else {
			w.flight.end()
		}
		return false
	}
	w.flight.mu.Lock()
	ended := w.flight.ended
	w.flight.mu.Unlock()
	return !ended
}
func (w *guestResponse) FlushError() error {
	if w.streaming.Load() && !w.authorized() {
		return context.Canceled
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}
func (w *guestResponse) Flush() { _ = w.FlushError() }
func (w *guestResponse) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	tracked := &guestConn{Conn: conn, response: w}
	w.flight.mu.Lock()
	w.flight.conn = tracked
	ended := w.flight.ended
	w.flight.mu.Unlock()
	if ended || !w.authorized() {
		_ = tracked.Close()
		return nil, nil, context.Canceled
	}
	// Preserve bytes read ahead during the upgrade, while routing all subsequent
	// traffic through the per-grant connection and its authorization checks.
	buffered, _ := rw.Reader.Peek(rw.Reader.Buffered())
	reader := bufio.NewReader(io.MultiReader(bytes.NewReader(bytes.Clone(buffered)), tracked))
	return tracked, bufio.NewReadWriter(reader, bufio.NewWriter(tracked)), nil
}

type guestConn struct {
	net.Conn
	response  *guestResponse
	closeOnce sync.Once
	closeErr  error
}

func (c *guestConn) Close() error {
	c.closeOnce.Do(func() {
		c.closeErr = c.Conn.Close()
		c.response.gate.release(c.response.flight)
	})
	return c.closeErr
}

func (c *guestConn) Read(b []byte) (int, error) {
	if !c.response.authorized() {
		return 0, context.Canceled
	}
	n, err := c.Conn.Read(b)
	if !c.response.authorized() {
		return 0, context.Canceled
	}
	return n, err
}
func (c *guestConn) Write(b []byte) (int, error) {
	if !c.response.authorized() {
		return 0, context.Canceled
	}
	return c.Conn.Write(b)
}
