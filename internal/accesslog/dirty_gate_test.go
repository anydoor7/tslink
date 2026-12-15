package accesslog

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anydoor7/tslink/internal/atomicfile"
)

func TestIdleStoreDoesNotRewriteHealthFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		var clock atomic.Int64
		clock.Store(testTime.UnixNano())
		now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }

		s, err := New(dir, Options{}, now)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { s.Close(); <-s.Done() }()

		// Let startup publish complete.
		synctest.Wait()
		healthPath := filepath.Join(dir, "access-log", "health.json")
		beforeInfo, err := os.Lstat(healthPath)
		if err != nil {
			t.Fatalf("startup did not publish health.json: %v", err)
		}
		beforeHealth := ReadHealth(dir)
		if !beforeHealth.UpdatedAt.Equal(testTime) {
			t.Fatalf("initial UpdatedAt = %v, want %v", beforeHealth.UpdatedAt, testTime)
		}

		// Advance clock and wait 5 seconds of virtual time with zero writes or drops.
		clock.Store(testTime.Add(5 * time.Second).UnixNano())
		time.Sleep(5 * time.Second)
		synctest.Wait()

		afterInfo, err := os.Lstat(healthPath)
		if err != nil {
			t.Fatalf("stat health.json after idle: %v", err)
		}
		if !os.SameFile(beforeInfo, afterInfo) {
			t.Fatalf("idle store replaced health.json during 5s idle window (unconditional periodic fsync)")
		}
		afterHealth := ReadHealth(dir)
		if !afterHealth.UpdatedAt.Equal(beforeHealth.UpdatedAt) {
			t.Fatalf("idle store rewrote health.json UpdatedAt from %v to %v", beforeHealth.UpdatedAt, afterHealth.UpdatedAt)
		}
	})
}

func TestDirtyStoreZeroIdleFsyncBoundedBatchAndCloseDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		var clock atomic.Int64
		clock.Store(testTime.UnixNano())
		now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }

		var healthWrites atomic.Int64
		var segmentSyncs atomic.Int64
		entered, release := make(chan struct{}), make(chan struct{})
		var gateOnce sync.Once

		// Build store with real disk I/O wrapped by exact call counters.
		s := &Store{
			dir:          filepath.Join(dir, "access-log"),
			opts:         Options{QueueSize: 128}.Defaults(),
			now:          now,
			queue:        make(chan queuedEvent, 128),
			stop:         make(chan struct{}),
			done:         make(chan struct{}),
			healthNotify: make(chan struct{}, 1),
			beforeAppend: func() { gateOnce.Do(func() { close(entered); <-release }) },
			healthWriteFn: func(path string, data []byte) error {
				if healthWrites.Add(1) == 1 {
					return errors.New("injected startup health fail")
				}
				return atomicfile.WriteFile(path, data)
			},
			segmentSyncFn: func(f *os.File) error {
				segmentSyncs.Add(1)
				return f.Sync()
			},
			health: Health{Enabled: true},
		}
		if err := atomicfile.EnsurePrivateDir(s.dir); err != nil {
			t.Fatal(err)
		}
		lockFile, err := os.OpenFile(filepath.Join(s.dir, "writer.lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		s.lock = lockFile
		go s.run()
		closed := false
		defer func() {
			if !closed {
				s.Close()
				<-s.Done()
			}
		}()

		// 1. Startup publishes once, then 10s idle produces 0 additional writes/fsyncs.
		synctest.Wait()
		time.Sleep(300 * time.Millisecond)
		synctest.Wait()
		if got := healthWrites.Load(); got != 2 {
			t.Fatalf("startup health writes = %d, want 2", got)
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if got := healthWrites.Load(); got != 2 {
			t.Fatalf("health writes after 10s idle = %d, want 2 (0 idle fsyncs)", got)
		}
		if got := segmentSyncs.Load(); got != 0 {
			t.Fatalf("segment syncs while idle = %d, want 0", got)
		}

		// 2. Burst of 33 events (1 triggers gate + 32 queued) batches segment fsyncs
		// and coalesces health.json publication.
		clock.Store(testTime.Add(10 * time.Second).UnixNano())
		for i := range 33 {
			e := event("burst", "alice", "/ok")
			e.Time = now().Add(time.Duration(i) * time.Millisecond)
			if !s.Record(e) {
				t.Fatalf("event %d dropped unexpectedly", i)
			}
		}
		<-entered
		close(release)
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()

		// 1 sync for the first gated event + 1 batched sync for the remaining 32.
		if got := segmentSyncs.Load(); got < 1 || got > 4 {
			t.Fatalf("segment syncs for 33 burst events = %d, want batched <=4", got)
		}
		writesAfterBurst := healthWrites.Load()
		if writesAfterBurst < 3 || writesAfterBurst > 5 {
			t.Fatalf("health writes after burst = %d, want coalesced in [3,5]", writesAfterBurst)
		}

		// 3. Return to idle for 10s: zero additional health writes or segment syncs.
		syncsAfterBurst := segmentSyncs.Load()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if got := healthWrites.Load(); got != writesAfterBurst {
			t.Fatalf("health writes grew during post-burst idle: %d -> %d", writesAfterBurst, got)
		}
		if got := segmentSyncs.Load(); got != syncsAfterBurst {
			t.Fatalf("segment syncs grew during post-burst idle: %d -> %d", syncsAfterBurst, got)
		}

		// 4. Graceful Close drains and writes final health snapshot durably.
		s.Close()
		<-s.Done()
		closed = true

		r, err := Query(dir, Filter{Limit: 100})
		if err != nil || r.Summary.Count != 33 {
			t.Fatalf("persisted burst events = %d (err=%v), want 33", r.Summary.Count, err)
		}
		h := ReadHealth(dir)
		if h.Drops != 0 || h.Error != "" || h.Size <= 0 || h.LastWrite == nil {
			t.Fatalf("final health mismatch: %+v", h)
		}
	})
}

func TestDirtyStoreConcurrentWritesAndCloseRace(t *testing.T) {
	dir := t.TempDir()
	s := newTestStore(t, dir, Options{QueueSize: 64}, func() time.Time { return testTime })
	var wg sync.WaitGroup
	const workers = 6
	const perWorker = 40
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range perWorker {
				e := event("concurrent", "alice", "/ok")
				e.Time = testTime.Add(time.Duration(id*perWorker+i) * time.Millisecond)
				s.Record(e)
			}
		}(w)
	}
	wg.Wait()
	closeStore(t, s)

	r, err := Query(dir, Filter{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	h := ReadHealth(dir)
	if uint64(r.Summary.Count)+h.Drops != workers*perWorker {
		t.Fatalf("lost events under concurrent writes: persisted=%d drops=%d total=%d", r.Summary.Count, h.Drops, workers*perWorker)
	}
}

func TestDirtyStoreBatchEdges(t *testing.T) {
	dir, now := t.TempDir(), func() time.Time { return testTime.Add(24 * time.Hour) }
	var sc atomic.Int64
	s := newTestStore(t, dir, Options{RetentionDays: 2, MaxBytes: 65536, PathMode: "full"}, now)
	closeStore(t, s)
	s.segmentSyncFn = func(f *os.File) error {
		if sc.Add(1) == 5 {
			return errors.New("fail")
		}
		return f.Sync()
	}
	d1, d2, old := event("d1", "alice", "/"+strings.Repeat("a/", 600)), event("d2", "alice", "/"+strings.Repeat("a/", 600)), event("old", "alice", "/x")
	d1.Time, d2.Time, old.Time = testTime, now(), testTime.Add(-72*time.Hour)
	batch := append(append([]Event{d1}, slices.Repeat([]Event{d2}, 60)...), old)
	if w, err := s.appendBatch(batch); err == nil || w == 0 || w >= 61 {
		t.Fatalf("partial batch: w=%d err=%v", w, err)
	}
	if files, err := segments(s.dir); err != nil || len(files) < 2 {
		t.Fatalf("multi-segment: got %d err=%v", len(files), err)
	}
}
