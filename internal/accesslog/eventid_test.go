package accesslog

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
)

func TestEventIDEncodingVectors(t *testing.T) {
	var zero, max eventID
	for i := range max {
		max[i] = 0xff
	}
	if zero.String() != "00000000000000000000000000" || max.String() != "7ZZZZZZZZZZZZZZZZZZZZZZZZZ" {
		t.Fatal(zero.String(), max.String())
	}
	var g eventIDs
	// ULID specification example time 1469918176385 -> 01ARYZ6S41.
	id, err := g.next(time.UnixMilli(1469918176385))
	if err != nil || !strings.HasPrefix(id, "01ARYZ6S41") {
		t.Fatal(id, err)
	}
	parsed, err := parseEventID(id)
	if err != nil || parsed.String() != id || !parsed.Time().Equal(time.UnixMilli(1469918176385)) {
		t.Fatal(parsed, err)
	}
	for _, bad := range []string{"", "8ZZZZZZZZZZZZZZZZZZZZZZZZZ", "01arYZ6S41TSV4RRFFQ69G5FAV", "01ARYZ6S41TSV4RRFFQ69G5FAU", "01ARYZ6S41TSV4RRFFQ69G5FA", "01ARYZ6S41TSV4RRFFQ69G5FAVX"} {
		if ValidateEventID(bad) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestEventIDsMonotonicWithinMillisecondAndRollback(t *testing.T) {
	var g eventIDs
	at := time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC)
	var ids []string
	for _, ts := range []time.Time{at, at, at.Add(-time.Hour), at.Add(time.Millisecond)} {
		id, err := g.next(ts)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if !sort.StringsAreSorted(ids) || len(map[string]bool{ids[0]: true, ids[1]: true, ids[2]: true, ids[3]: true}) != 4 {
		t.Fatalf("not strictly increasing: %v", ids)
	}
	var full eventIDs
	for i := 6; i < 16; i++ {
		full.last[i] = 0xff
	}
	full.set = true
	if _, err := full.next(time.Unix(0, 0)); err == nil {
		t.Fatal("overflow must fail rather than repeat an ID")
	}
}

// IDs are assigned by the single worker in append order, replace producer
// values, and stay increasing after a restart with the clock moved back.
func TestStoreEventIDsAcrossRestartAndClockRollback(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC)
	for _, now := range []time.Time{at, at.Add(-2 * time.Hour)} {
		s, err := New(dir, Options{}, func() time.Time { return now })
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			s.Record(Event{Kind: "http", App: "photos", Decision: "allowed", EventID: "01ARYZ6S41TSV4RRFFQ69G5FAV", Time: at})
		}
		s.Close()
		<-s.Done()
	}
	ids := fileEventIDs(t, dir)
	if len(ids) != 6 || !sort.StringsAreSorted(ids) || len(dedupe(ids)) != 6 {
		t.Fatalf("ids %v", ids)
	}
	for _, id := range ids {
		if id == "01ARYZ6S41TSV4RRFFQ69G5FAV" {
			t.Fatal("producer event_id was kept")
		}
	}
}

func fileEventIDs(t *testing.T, configDir string) []string {
	t.Helper()
	files, err := segments(filepath.Join(configDir, "access-log"))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, f := range files {
		file, err := os.Open(filepath.Join(configDir, "access-log", f.name))
		if err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			var e Event
			if err := json.Unmarshal(scanner.Bytes(), &e); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, e.EventID)
		}
		file.Close()
	}
	return ids
}

func dedupe(s []string) map[string]bool {
	m := map[string]bool{}
	for _, v := range s {
		m[v] = true
	}
	return m
}

func TestSanitizerAllowlistsCallerPolicyNames(t *testing.T) {
	for _, reason := range callerpolicy.Reasons() {
		if got := sanitize(Event{Kind: "http", Decision: "denied", Reason: reason}).Reason; got != reason {
			t.Errorf("%s -> %s", reason, got)
		}
	}
	if got := sanitize(Event{Kind: callerpolicy.EventKindControl}).Kind; got != "control" {
		t.Fatal(got)
	}
	// Negative controls: unknown values still collapse.
	if got := sanitize(Event{Kind: "http", Decision: "denied", Reason: "some_new_reason"}).Reason; got != "unavailable" {
		t.Fatal(got)
	}
	if got := sanitize(Event{Kind: "controls"}).Kind; got != "unknown" {
		t.Fatal(got)
	}
	// Allowed events still keep no denial reason.
	if got := sanitize(Event{Kind: "http", Reason: callerpolicy.ReasonRateLimited}).Reason; got != "" {
		t.Fatal(got)
	}
	e := sanitize(Event{Kind: "http", Decision: "denied", CallerKind: "robot", RequestID: "req 1\n", Rule: "2", Pool: "p1", Lease: "https://x", BlockID: "blk-1", EventID: "x"})
	if e.CallerKind != "unknown" || e.RequestID != "[redacted]" || e.Rule != "2" || e.Pool != "p1" || e.Lease != "[redacted]" || e.BlockID != "blk-1" || e.EventID != "" {
		t.Fatalf("%+v", e)
	}
	for _, kind := range []string{"", CallerKindPerson, CallerKindMachine} {
		if got := sanitize(Event{CallerKind: kind}).CallerKind; got != kind {
			t.Fatal(kind, got)
		}
	}
}

// INV-4: the event carries typed metadata only. Adding any request header,
// body, query or URL field must fail here.
func TestEventSchemaHasNoRequestContentFields(t *testing.T) {
	want := []string{"bytes_in", "bytes_out", "block_id", "caller_kind", "changes", "connection", "decision", "duration_ms", "error_class", "event_id", "grant", "guest", "identity", "kind", "lease", "mcp", "method", "app", "path", "pool", "reason", "request_id", "rule", "schema_version", "status", "surface", "time", "via"}
	var got []string
	typ := reflect.TypeOf(Event{})
	for i := 0; i < typ.NumField(); i++ {
		name := strings.Split(typ.Field(i).Tag.Get("json"), ",")[0]
		if name != "-" {
			got = append(got, name)
		}
	}
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("event fields %v", got)
	}
	e := sanitize(Event{Kind: "http", Path: "/a?token=secret#frag"})
	if e.Path != "/a" {
		t.Fatal(e.Path)
	}
}
