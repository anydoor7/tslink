package accesslog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// stepper runs Follow in the background and hands control back after every
// pass, so tests mutate the directory between passes without sleeping.
type stepper struct {
	t      *testing.T
	pass   chan []FollowItem
	resume chan struct{}
	done   chan error
	cancel context.CancelFunc
}

func startFollow(t *testing.T, dir string, o FollowOptions) *stepper {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := &stepper{t: t, pass: make(chan []FollowItem), resume: make(chan struct{}), done: make(chan error, 1), cancel: cancel}
	var batch []FollowItem
	o.Poll = time.Millisecond
	o.afterPass = func() {
		select {
		case s.pass <- batch:
		case <-ctx.Done():
			return
		}
		batch = nil
		select {
		case <-s.resume:
		case <-ctx.Done():
		}
	}
	go func() {
		s.done <- Follow(ctx, dir, o, func(item FollowItem) error {
			batch = append(batch, item)
			return nil
		})
	}()
	t.Cleanup(func() { s.stop() })
	return s
}

// next lets one pass run and returns what it emitted.
func (s *stepper) next() []FollowItem {
	s.t.Helper()
	select {
	case b := <-s.pass:
		return b
	case err := <-s.done:
		s.t.Fatalf("follow ended: %v", err)
	case <-time.After(10 * time.Second):
		s.t.Fatal("follow pass timed out")
	}
	return nil
}

func (s *stepper) step() []FollowItem {
	s.resume <- struct{}{}
	return s.next()
}

func (s *stepper) stop() {
	if s.cancel == nil {
		return
	}
	s.cancel()
	s.cancel = nil
	if err := <-s.done; !errors.Is(err, context.Canceled) {
		s.t.Errorf("follow returned %v", err)
	}
}

func writeSegment(t *testing.T, dir, name string, events ...Event) {
	t.Helper()
	path := filepath.Join(dir, "access-log", name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, e := range events {
		e.SchemaVersion = SchemaVersion
		data, _ := json.Marshal(e)
		if _, err := f.Write(append(data, '\n')); err != nil {
			t.Fatal(err)
		}
	}
}

func ev(id, app string) Event {
	return Event{Kind: "http", App: app, EventID: id, Decision: "allowed", Time: time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC)}
}

func eventIDsOf(items []FollowItem) []string {
	out := []string{}
	for _, it := range items {
		if it.Event != nil {
			out = append(out, it.Event.EventID)
		} else {
			out = append(out, "gap:"+it.Gap)
		}
	}
	return out
}

const (
	id1 = "01Q3G91PW00000000000000001"
	id2 = "01Q3G91PW00000000000000002"
	id3 = "01Q3G91QV80000000000000007"
	id4 = "01Q3G91RTG0000000000000005"
	id5 = "01Q3G91RTG0000000000000006"
)

func TestFollowTailsAcrossRotationWithoutReplay(t *testing.T) {
	dir := t.TempDir()
	writeSegment(t, dir, "2030-01-02-000000.jsonl", ev(id1, "photos"))
	f := startFollow(t, dir, FollowOptions{})
	if got := f.next(); len(got) != 0 {
		t.Fatalf("tail replayed history: %v", eventIDsOf(got))
	}
	writeSegment(t, dir, "2030-01-02-000000.jsonl", ev(id2, "photos"))
	// Size rotation and a day rotation appear between two passes.
	writeSegment(t, dir, "2030-01-02-000001.jsonl", ev(id3, "photos"))
	writeSegment(t, dir, "2030-01-03-000000.jsonl", ev(id4, "photos"))
	if got := eventIDsOf(f.step()); !reflect.DeepEqual(got, []string{id2, id3, id4}) {
		t.Fatal(got)
	}
	// The writer rotates again; the previous segment is evicted after being
	// fully read, which is not a gap.
	if err := os.Remove(filepath.Join(dir, "access-log", "2030-01-02-000000.jsonl")); err != nil {
		t.Fatal(err)
	}
	writeSegment(t, dir, "2030-01-03-000001.jsonl", ev(id5, "photos"))
	if got := eventIDsOf(f.step()); !reflect.DeepEqual(got, []string{id5}) {
		t.Fatal(got)
	}
	if got := f.step(); len(got) != 0 {
		t.Fatalf("duplicate emission %v", eventIDsOf(got))
	}
}

func TestFollowResumesAfterCursor(t *testing.T) {
	dir := t.TempDir()
	writeSegment(t, dir, "2030-01-02-000000.jsonl", Event{Kind: "http", App: "photos"}, ev(id1, "photos"), ev(id2, "docs"))
	writeSegment(t, dir, "2030-01-02-000001.jsonl", ev(id3, "photos"))
	before := treeDigest(t, dir)
	f := startFollow(t, dir, FollowOptions{AfterEventID: id1})
	if got := eventIDsOf(f.next()); !reflect.DeepEqual(got, []string{id2, id3}) {
		t.Fatal(got)
	}
	writeSegment(t, dir, "2030-01-02-000001.jsonl", ev(id4, "photos"))
	if got := eventIDsOf(f.step()); !reflect.DeepEqual(got, []string{id4}) {
		t.Fatal(got)
	}
	f.stop()
	// A cursor no longer retained: rotated gap first, then what remains.
	f = startFollow(t, dir, FollowOptions{AfterEventID: "01Q3G91PW00000000000000003"})
	if got := eventIDsOf(f.next()); !reflect.DeepEqual(got, []string{"gap:rotated", id3, id4}) {
		t.Fatal(got)
	}
	f.stop()
	writeSegment(t, dir, "2030-01-02-000001.jsonl")
	// Read-only: only the test's own appends changed anything.
	before["access-log/2030-01-02-000001.jsonl"] = treeDigest(t, dir)["access-log/2030-01-02-000001.jsonl"]
	if after := treeDigest(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatalf("follow changed files:\n%v\n%v", before, after)
	}
}

func TestFollowReplacedSegmentAndUnreadEviction(t *testing.T) {
	dir := t.TempDir()
	name := "2030-01-02-000000.jsonl"
	writeSegment(t, dir, name, ev(id1, "photos"), ev(id2, "photos"))
	f := startFollow(t, dir, FollowOptions{})
	f.next()
	// Eviction removed the segment and the writer reused its name with a
	// shorter file: rotated gap, then the new file from its start.
	path := filepath.Join(dir, "access-log", name)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeSegment(t, dir, name, ev(id3, "photos"))
	if got := eventIDsOf(f.step()); !reflect.DeepEqual(got, []string{"gap:rotated", id3}) {
		t.Fatal(got)
	}
	// A fully read segment the writer had already rotated away from is
	// evicted: no gap.
	other := "2030-01-02-000001.jsonl"
	writeSegment(t, dir, other, ev(id4, "photos"))
	if got := eventIDsOf(f.step()); !reflect.DeepEqual(got, []string{id4}) {
		t.Fatal(got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := f.step(); len(got) != 0 {
		t.Fatalf("fully read eviction is not a gap: %v", eventIDsOf(got))
	}
	// Observed bytes not yet readable (an unfinished record), then evicted:
	// what it held is lost, so a rotated gap.
	third := "2030-01-02-000002.jsonl"
	if err := os.WriteFile(filepath.Join(dir, "access-log", third), []byte(`{"schema_version":1`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := f.step(); len(got) != 0 {
		t.Fatalf("partial record emitted: %v", eventIDsOf(got))
	}
	if err := os.Remove(filepath.Join(dir, "access-log", third)); err != nil {
		t.Fatal(err)
	}
	if got := eventIDsOf(f.step()); !reflect.DeepEqual(got, []string{"gap:rotated"}) {
		t.Fatal(got)
	}
}

func TestFollowPartialLineAndFilters(t *testing.T) {
	dir := t.TempDir()
	name := "2030-01-02-000000.jsonl"
	writeSegment(t, dir, name)
	f := startFollow(t, dir, FollowOptions{Filter: Filter{AllowedApps: []string{"photos"}}})
	f.next()
	line, _ := json.Marshal(Event{SchemaVersion: 1, Kind: "http", App: "photos", EventID: id2})
	file, err := os.OpenFile(filepath.Join(dir, "access-log", name), os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	writeSegment(t, dir, name, ev(id1, "docs"))
	file.Write(line[:10])
	if got := f.step(); len(got) != 0 {
		t.Fatalf("emitted unauthorized or partial record: %v", eventIDsOf(got))
	}
	file.Write(append(line[10:], '\n'))
	if got := eventIDsOf(f.step()); !reflect.DeepEqual(got, []string{id2}) {
		t.Fatal(got)
	}
}

func TestFollowReportsWriterDrops(t *testing.T) {
	dir := t.TempDir()
	writeSegment(t, dir, "2030-01-02-000000.jsonl", ev(id1, "photos"))
	health := func(drops uint64, at time.Time) {
		data, _ := json.Marshal(Health{Enabled: true, Drops: drops, LastDropAt: &at})
		if err := os.WriteFile(filepath.Join(dir, "access-log", "health.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cursorTime, _ := parseEventID(id1)
	health(2, cursorTime.Time().Add(-time.Second))
	f := startFollow(t, dir, FollowOptions{AfterEventID: id1})
	if got := f.next(); len(got) != 0 {
		t.Fatalf("old drop reported: %v", eventIDsOf(got))
	}
	health(3, cursorTime.Time().Add(time.Minute))
	if got := eventIDsOf(f.step()); !reflect.DeepEqual(got, []string{"gap:dropped"}) {
		t.Fatal(got)
	}
	if got := f.step(); len(got) != 0 {
		t.Fatalf("same drop reported twice: %v", eventIDsOf(got))
	}
	f.stop()
	// A drop at or after the cursor's write time is reported on resume.
	f = startFollow(t, dir, FollowOptions{AfterEventID: id1})
	if got := eventIDsOf(f.next()); !reflect.DeepEqual(got, []string{"gap:dropped"}) {
		t.Fatal(got)
	}
}

// Follow against a live store: events written across size rotation arrive
// once, in order, and the tail writes nothing.
func TestFollowLiveStoreReadOnly(t *testing.T) {
	dir := t.TempDir()
	var clock atomic.Int64
	clock.Store(time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC).UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	s, err := New(dir, Options{MaxBytes: 1 << 20, QueueSize: 65536}, now)
	if err != nil {
		t.Fatal(err)
	}
	f := startFollow(t, dir, FollowOptions{})
	f.next()
	// 1 MiB cap -> 256 KiB segments; 300 records of ~2.2 KiB rotate by size
	// on both days and stay under the eviction cap.
	const n = 300
	tags := make([]string, 10)
	for i := range tags {
		tags[i] = "tag:" + strings.Repeat("t", 200)
	}
	for i := 0; i < n; i++ {
		if !s.Record(Event{Kind: "http", App: "photos", Decision: "allowed", Path: "/p", Identity: Identity{Tags: tags}}) {
			t.Fatal("drop")
		}
		if i == n/2 {
			clock.Add(int64(24 * time.Hour)) // day rotation mid-stream
		}
	}
	s.Close()
	<-s.Done()
	ids := fileEventIDs(t, dir)
	files, _ := segments(filepath.Join(dir, "access-log"))
	if len(ids) != n || len(files) < 3 {
		t.Fatalf("setup: %d ids in %d segments", len(ids), len(files))
	}
	var got []string
	for i := 0; i < 5 && len(got) < n; i++ {
		got = append(got, eventIDsOf(f.step())...)
	}
	if !reflect.DeepEqual(got, ids) {
		t.Fatalf("follow emitted %d, want %d in file order", len(got), len(ids))
	}
}

// treeDigest maps every path under dir to its mode, size, mtime and content.
func treeDigest(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		// On Windows a directory is compared by mode and by the entries
		// below it: NTFS moves its mtime with the test's own appends.
		v := info.Mode().String()
		if !info.Mode().IsRegular() && runtime.GOOS != "windows" {
			v += fmt.Sprintf(" %d %d", info.Size(), info.ModTime().UnixNano())
		}
		if info.Mode().IsRegular() {
			v += fmt.Sprintf(" %d %d", info.Size(), info.ModTime().UnixNano())
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			v += " " + string(data)
		}
		out[filepath.ToSlash(rel)] = v
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The newest segment of a day may grow after a pass; if it is evicted before
// the next pass, what was appended is gone, so a rotated gap even though the
// follower had read everything it saw.
func TestFollowEvictedGrowingSegmentIsAGap(t *testing.T) {
	dir := t.TempDir()
	writeSegment(t, dir, "2030-01-02-000000.jsonl", ev(id1, "photos"))
	f := startFollow(t, dir, FollowOptions{})
	f.next()
	writeSegment(t, dir, "2030-01-02-000000.jsonl", ev(id2, "photos"))
	if err := os.Remove(filepath.Join(dir, "access-log", "2030-01-02-000000.jsonl")); err != nil {
		t.Fatal(err)
	}
	writeSegment(t, dir, "2030-01-02-000001.jsonl", ev(id3, "photos"))
	got := eventIDsOf(f.step())
	if !reflect.DeepEqual(got, []string{id3, "gap:rotated"}) {
		t.Fatal(got)
	}
}

// A replacement at least as long as the read offset is caught by file
// identity, not size.
func TestFollowSameLengthReplacementIsAGap(t *testing.T) {
	dir := t.TempDir()
	name := "2030-01-02-000000.jsonl"
	writeSegment(t, dir, name, ev(id1, "photos"))
	f := startFollow(t, dir, FollowOptions{})
	f.next()
	path := filepath.Join(dir, "access-log", name)
	if err := os.Rename(path, path+".old"); err != nil { // keep the inode alive so it is not reused
		t.Fatal(err)
	}
	writeSegment(t, dir, name, ev(id2, "photos"), ev(id3, "photos"))
	if got := eventIDsOf(f.step()); !reflect.DeepEqual(got, []string{"gap:rotated", id2, id3}) {
		t.Fatal(got)
	}
}

// The cursor bounds only the history present at start: after a cursor above
// everything on disk, later appends are still emitted.
func TestFollowCursorDoesNotFilterNewAppends(t *testing.T) {
	dir := t.TempDir()
	writeSegment(t, dir, "2030-01-02-000000.jsonl", ev(id1, "photos"))
	f := startFollow(t, dir, FollowOptions{AfterEventID: id5})
	if got := eventIDsOf(f.next()); !reflect.DeepEqual(got, []string{"gap:rotated"}) {
		t.Fatal(got)
	}
	writeSegment(t, dir, "2030-01-02-000000.jsonl", ev(id2, "photos"))
	if got := eventIDsOf(f.step()); !reflect.DeepEqual(got, []string{id2}) {
		t.Fatal(got)
	}
}
