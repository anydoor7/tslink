package accesslog

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func mixedFixture(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/mixed-v04-v05.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err = os.MkdirAll(filepath.Join(dir, "access-log"), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "access-log", "2030-01-02-000000.jsonl"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestMixedVersionGolden(t *testing.T) {
	dir := mixedFixture(t)
	path := filepath.Join(dir, "access-log", "2030-01-02-000000.jsonl")
	before, _ := os.ReadFile(path)
	raw, err := os.ReadFile("testdata/mixed-expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Cases []struct {
			Name        string   `json:"name"`
			After       string   `json:"after_event_id"`
			AllowedApps []string `json:"allowed_apps"`
			Limit       int      `json:"limit"`
			EventIDs    []string `json:"event_ids"`
			Count       int      `json:"count"`
			Truncated   bool     `json:"truncated"`
			Next        string   `json:"next_after_event_id"`
			GapReasons  []string `json:"gap_reasons"`
		} `json:"cases"`
	}
	if err = json.Unmarshal(raw, &golden); err != nil || len(golden.Cases) == 0 {
		t.Fatal(err)
	}
	for _, c := range golden.Cases {
		r, err := Query(dir, Filter{AfterEventID: c.After, AllowedApps: c.AllowedApps, Limit: c.Limit})
		if err != nil {
			t.Fatal(c.Name, err)
		}
		ids := []string{}
		for _, e := range r.Events {
			ids = append(ids, e.EventID)
		}
		if !reflect.DeepEqual(ids, c.EventIDs) || r.Summary.Count != c.Count || r.Truncated != c.Truncated || r.NextAfterEventID != c.Next || !reflect.DeepEqual(r.GapReasons, c.GapReasons) || r.Gap != (len(c.GapReasons) > 0) {
			t.Errorf("%s: ids=%v count=%d truncated=%t next=%s gaps=%v", c.Name, ids, r.Summary.Count, r.Truncated, r.NextAfterEventID, r.GapReasons)
		}
	}
	// v0.5 fields survive the reader; a v0.4-shaped reader ignores them.
	r, err := Query(dir, Filter{AfterEventID: "01Q3G91PW00000000000000002", Limit: 1})
	if err != nil || len(r.Events) != 1 {
		t.Fatal(r, err)
	}
	if e := r.Events[0]; e.RequestID != "req-2" || e.CallerKind != "machine" || e.Rule != "0" || e.Pool != "p1" || e.Lease != "l-1" {
		t.Fatalf("%+v", e)
	}
	type v04Event struct {
		SchemaVersion int       `json:"schema_version"`
		Time          time.Time `json:"time"`
		Kind          string    `json:"kind"`
		App           string    `json:"app"`
		Decision      string    `json:"decision"`
	}
	for _, line := range splitLines(before) {
		var old v04Event
		if err := json.Unmarshal(line, &old); err != nil || old.SchemaVersion != 1 || old.App == "" {
			t.Fatalf("v0.4 reader rejected %s: %v", line, err)
		}
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("query rewrote history")
	}
	if _, err := Query(dir, Filter{AfterEventID: "not-a-ulid"}); err == nil {
		t.Fatal("invalid cursor accepted")
	}
}

func splitLines(b []byte) [][]byte {
	var out [][]byte
	start := 0
	for i, c := range b {
		if c == '\n' {
			out = append(out, b[start:i])
			start = i + 1
		}
	}
	return out
}

// Drops come from the store itself: a stalled worker with a one-slot queue
// drops the third event and stamps LastDropAt, and a cursor before that time
// reports a dropped gap. A cursor written after the drop does not.
func TestCursorDroppedGapFromStoreHealth(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC)
	release := make(chan struct{})
	entered := make(chan struct{}, 8)
	s, err := newStore(dir, Options{QueueSize: 1}, func() time.Time { return at }, func() { entered <- struct{}{}; <-release })
	if err != nil {
		t.Fatal(err)
	}
	s.Record(Event{Kind: "http", App: "photos"})
	<-entered // first event is in the stalled worker
	s.Record(Event{Kind: "http", App: "photos"})
	if s.Record(Event{Kind: "http", App: "photos"}) {
		t.Fatal("expected a drop")
	}
	if h := s.Health(); h.Drops != 1 || h.LastDropAt == nil || !h.LastDropAt.Equal(at) {
		t.Fatalf("health %+v", h)
	}
	close(release)
	s.Close()
	<-s.Done()
	ids := fileEventIDs(t, dir)
	if len(ids) != 2 {
		t.Fatal(ids)
	}
	r, err := Query(dir, Filter{AfterEventID: ids[0]})
	if err != nil || !r.Gap || !reflect.DeepEqual(r.GapReasons, []string{GapDropped}) || len(r.Events) != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	// Later writer run: the persisted drop time carries over and is older than
	// the new cursor.
	later := at.Add(time.Hour)
	s, err = New(dir, Options{}, func() time.Time { return later })
	if err != nil {
		t.Fatal(err)
	}
	s.Record(Event{Kind: "http", App: "photos"})
	s.Record(Event{Kind: "http", App: "photos"})
	s.Close()
	<-s.Done()
	if h := ReadHealth(dir); h.LastDropAt == nil || !h.LastDropAt.Equal(at) || h.Drops != 1 {
		t.Fatalf("persisted health %+v", h)
	}
	ids = fileEventIDs(t, dir)
	r, err = Query(dir, Filter{AfterEventID: ids[2]})
	if err != nil || r.Gap || len(r.Events) != 1 || r.Events[0].EventID != ids[3] {
		t.Fatalf("%+v %v", r, err)
	}
}

// A cursor whose segment was evicted reports rotated, with the retained
// events after it; the same cursor before eviction reports no gap.
func TestCursorRotatedGapAfterEviction(t *testing.T) {
	dir := t.TempDir()
	day := time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC)
	now := day
	s, err := New(dir, Options{RetentionDays: 1}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	s.Record(Event{Kind: "http", App: "photos"})
	s.Close()
	<-s.Done()
	first := fileEventIDs(t, dir)[0]
	if r, err := Query(dir, Filter{AfterEventID: first}); err != nil || r.Gap {
		t.Fatalf("control %+v %v", r, err)
	}
	now = day.Add(24 * time.Hour)
	s, err = New(dir, Options{RetentionDays: 1}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	s.Record(Event{Kind: "http", App: "photos"})
	s.Close()
	<-s.Done()
	r, err := Query(dir, Filter{AfterEventID: first})
	if err != nil || !reflect.DeepEqual(r.GapReasons, []string{GapRotated}) || len(r.Events) != 1 || r.Events[0].EventID <= first {
		t.Fatalf("%+v %v", r, err)
	}
}

// Drops counted while the writer could not start reach cursor readers once a
// later start succeeds, without double counting in Lifecycle health.
func TestCursorDroppedGapWhileWriterWasDown(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC)
	now := func() time.Time { return at }
	holder, err := New(dir, Options{}, now)
	if err != nil {
		t.Fatal(err)
	}
	holder.Record(Event{Kind: "http", App: "photos"})
	l := NewLifecycle(dir, Options{}, now) // lock held: start fails
	for i := 0; i < 5; i++ {
		l.Record(Event{Kind: "http", App: "photos"})
	}
	holder.Close()
	<-holder.Done()
	cursor := fileEventIDs(t, dir)[0]
	l.Retry(at)
	l.Record(Event{Kind: "http", App: "photos"})
	if h := l.Health(); h.Drops != 5 {
		t.Fatalf("lifecycle drops %d, want 5", h.Drops)
	}
	l.Close()
	<-l.Done()
	r, err := Query(dir, Filter{AfterEventID: cursor})
	if err != nil || len(r.Events) != 1 || !reflect.DeepEqual(r.GapReasons, []string{GapDropped}) {
		t.Fatalf("%+v %v", r, err)
	}
}

// Cursor pages span segments in ID order with a limit smaller than the
// backlog, and stay fast for a large page.
func TestCursorPagesAcrossSegments(t *testing.T) {
	dir := t.TempDir()
	var ids []string
	var g eventIDs
	at := time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC)
	for seg := 0; seg < 4; seg++ {
		var events []Event
		for i := 0; i < 3000; i++ {
			id, _ := g.next(at)
			ids = append(ids, id)
			events = append(events, ev(id, "photos"))
		}
		writeSegment(t, dir, fmt.Sprintf("2030-01-02-%06d.jsonl", seg), events...)
	}
	r, err := Query(dir, Filter{AfterEventID: ids[0], Limit: 2})
	if err != nil || len(r.Events) != 2 || r.Events[0].EventID != ids[1] || r.Events[1].EventID != ids[2] || !r.Truncated || r.Summary.Count != len(ids)-1 {
		t.Fatalf("%v %v", r.Events, err)
	}
	start := time.Now()
	r, err = Query(dir, Filter{AfterEventID: ids[0], Limit: 10000})
	if err != nil || len(r.Events) != 10000 || r.Events[9999].EventID != ids[10000] || r.NextAfterEventID != ids[10000] {
		t.Fatalf("%d %v", len(r.Events), err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("large cursor page took %s", d)
	}
}
