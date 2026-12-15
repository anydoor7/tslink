package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anydoor7/tslink/internal/registry"
)

func TestGuestMonitorIdleZeroPollingAndActiveExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "registry.json")
		svc := registry.Service{Name: "photos", Type: registry.TypeProxy, Target: "http://127.0.0.1:1"}
		if _, err := registry.Add(path, svc); err != nil {
			t.Fatal(err)
		}
		view, _, err := registry.CreateGuest(path, registry.CreateGuestOptions{
			App:       svc.Name,
			Value:     "2h",
			PublicAck: true,
			Now:       accessTestTime,
		})
		if err != nil {
			t.Fatal(err)
		}

		var clock atomic.Int64
		clock.Store(accessTestTime.UnixNano())
		now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }

		nonce := strings.Repeat("s", 43)
		inHandler := make(chan struct{})
		handlerDone := make(chan struct{})
		g := &guestGate{
			path:     path,
			svc:      svc,
			now:      now,
			sessions: map[[32]byte]guestSession{guestKey(nonce): {id: view.ID, expiry: view.ExpiresAt}},
			flights:  make(map[*guestFlight]struct{}),
			stop:     make(chan struct{}),
			done:     make(chan struct{}),
			app: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(inHandler)
				<-r.Context().Done()
				close(handlerDone)
			}),
		}
		go g.monitor(nil)
		defer func() { close(g.stop); <-g.done }()

		// 1. Idle gate with zero active flights must run ZERO 50ms poll ticks.
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if got := g.pollTicks.Load(); got != 0 {
			t.Fatalf("idle guestGate executed %d 50ms poll ticks over 5s, want 0", got)
		}

		// 2. Starting an active guest flight arms polling; advancing the injected
		// clock past expiry ends the flight promptly.
		reqDone := make(chan struct{})
		go func() {
			defer close(reqDone)
			r := httptest.NewRequest(http.MethodGet, "https://photos.test/stream", nil)
			r = r.WithContext(context.WithValue(r.Context(), accessFunnelKey{}, true))
			r.AddCookie(&http.Cookie{Name: guestCookie, Value: nonce})
			g.ServeHTTP(httptest.NewRecorder(), r)
		}()
		<-inHandler
		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		if got := g.pollTicks.Load(); got == 0 {
			t.Fatal("active guest flight did not arm fallback poll ticker")
		}

		clock.Store(view.ExpiresAt.UnixNano())
		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		select {
		case <-handlerDone:
		default:
			t.Fatal("active guest flight was not terminated after injected-clock expiry")
		}
		<-reqDone
		synctest.Wait()

		// 3. Once the flight ends, polling disarms and stays at 0 growth over 5s idle.
		ticksAfterRelease := g.pollTicks.Load()
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if got := g.pollTicks.Load(); got != ticksAfterRelease {
			t.Fatalf("guestGate kept polling after all flights ended: %d -> %d", ticksAfterRelease, got)
		}
	})
}

func TestGuestMonitorConcurrentFlightTransitionsRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	svc := registry.Service{Name: "photos", Type: registry.TypeProxy, Target: "http://127.0.0.1:1"}
	if _, err := registry.Add(path, svc); err != nil {
		t.Fatal(err)
	}
	view, _, err := registry.CreateGuest(path, registry.CreateGuestOptions{
		App:       svc.Name,
		Value:     "2h",
		PublicAck: true,
		Now:       accessTestTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	nonce := strings.Repeat("r", 43)
	g := newGuestGate(path, svc, func() time.Time { return accessTestTime }, nil, http.NotFoundHandler(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})).(*guestGate)
	defer g.Close()
	g.mu.Lock()
	g.sessions[guestKey(nonce)] = guestSession{id: view.ID, expiry: view.ExpiresAt}
	g.mu.Unlock()

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				r := httptest.NewRequest(http.MethodGet, "https://photos.test/", nil)
				r = r.WithContext(context.WithValue(r.Context(), accessFunnelKey{}, true))
				r.AddCookie(&http.Cookie{Name: guestCookie, Value: nonce})
				w := httptest.NewRecorder()
				g.ServeHTTP(w, r)
				if w.Code != http.StatusNoContent {
					t.Errorf("concurrent guest request status = %d, want 204", w.Code)
				}
			}
		}()
	}
	wg.Wait()
}
