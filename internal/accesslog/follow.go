package accesslog

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// FollowItem is one tail record: an event, or a gap marker naming why events
// may be missing at that point.
type FollowItem struct {
	Event *Event `json:"event,omitempty"`
	Gap   string `json:"gap,omitempty"` // rotated or dropped
}

// FollowOptions selects what a tail emits. Filter applies its authority, app,
// who and decision terms; time bounds and limits do not apply to a tail.
type FollowOptions struct {
	Filter Filter
	// AfterEventID replays retained events after the cursor, then tails.
	// Without it the tail starts at the current end of every segment.
	AfterEventID string
	Poll         time.Duration // 0 uses 250ms
	// afterPass runs after each pass in tests, to step the tail deterministically.
	afterPass func()
}

func (o FollowOptions) validate() error {
	f := o.Filter
	if f.Since != nil || f.Until != nil || f.Limit != 0 || f.AfterEventID != "" {
		return fmt.Errorf("follow does not accept since, until or limit")
	}
	if err := f.Validate(); err != nil {
		return err
	}
	if o.AfterEventID != "" {
		if err := ValidateEventID(o.AfterEventID); err != nil {
			return fmt.Errorf("after: %v", err)
		}
	}
	return nil
}

// followed is the read position in one segment.
type followed struct {
	info   os.FileInfo
	offset int64 // after the last complete record read
	seen   int64 // last observed size
	// lastOfDay: the newest segment of its day at the last pass, so the
	// writer may have appended to it since.
	lastOfDay bool
}

// Follow is a read-only, best-effort tail: it observes the log, it is not a
// delivery guarantee. It never writes, locks or changes permissions. Every
// segment is tracked by name and file identity, so a new segment after
// rotation is read from its start and a replaced or truncated segment is read
// again from its start after a "rotated" gap. A segment removed by eviction
// with unread bytes, a cursor no longer retained, and writer drops after the
// cursor (or during the tail) are reported as gaps, never skipped silently.
// Records are emitted in file order; within a segment that is write order.
// Follow returns ctx's error when ctx ends, or the first emit or read error.
func Follow(ctx context.Context, configDir string, o FollowOptions, emit func(FollowItem) error) error {
	if err := o.validate(); err != nil {
		return err
	}
	poll := o.Poll
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	dir := filepath.Join(configDir, "access-log")
	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		return fmt.Errorf("unsafe access log directory")
	}
	cursor := o.AfterEventID
	var emitErr error
	consume := func(e Event) {
		if emitErr != nil || cursor != "" && (ValidateEventID(e.EventID) != nil || e.EventID <= cursor) || !o.Filter.matches(e) {
			return
		}
		emitErr = emit(FollowItem{Event: &e})
	}
	gap := func(reason string) error { return emit(FollowItem{Gap: reason}) }

	files, err := segments(dir)
	if err != nil {
		return err
	}
	tracked := map[string]*followed{}
	for _, f := range files {
		tracked[f.name] = &followed{info: f.info, seen: f.size}
		if cursor == "" {
			tracked[f.name].offset = f.size
		}
	}
	drops := ReadHealth(configDir).Drops
	if cursor != "" {
		found := false
		for _, f := range files {
			if _, err := readSegment(dir, f.name, 0, f.size, func(e Event) { found = found || e.EventID == cursor }); err != nil {
				return err
			}
		}
		for _, reason := range cursorGaps(configDir, cursor, found) {
			if err := gap(reason); err != nil {
				return err
			}
		}
	}

	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		// First pass runs immediately: it replays after a cursor.
		files, err := segments(dir)
		if err != nil {
			return err
		}
		present := map[string]bool{}
		newestOfDay := map[string]string{}
		for _, f := range files {
			newestOfDay[f.name[:10]] = f.name // segments are sorted by name
		}
		for _, f := range files {
			present[f.name] = true
			t := tracked[f.name]
			if t == nil {
				t = &followed{info: f.info}
				tracked[f.name] = t
			} else if f.size < t.offset || !os.SameFile(t.info, f.info) {
				// Same name, different file: eviction removed it and the
				// writer reused the name. What it held past our offset is lost.
				if err := gap(GapRotated); err != nil {
					return err
				}
				t.info, t.offset = f.info, 0
			}
			t.seen = f.size
			t.lastOfDay = newestOfDay[f.name[:10]] == f.name
			if f.size > t.offset {
				t.offset, err = readSegment(dir, f.name, t.offset, f.size, consume)
				if emitErr != nil {
					return emitErr
				}
				if err != nil {
					return err
				}
			}
		}
		for name, t := range tracked {
			if !present[name] {
				// Eviction is oldest first: losing a segment the writer could
				// still append to means everything written since our last
				// pass may be gone, including whole segments never seen.
				if t.offset < t.seen || t.lastOfDay {
					if err := gap(GapRotated); err != nil {
						return err
					}
				}
				delete(tracked, name)
			}
		}
		if h := ReadHealth(configDir); h.Drops > drops {
			drops = h.Drops
			if err := gap(GapDropped); err != nil {
				return err
			}
		}
		// The cursor bounds only the history present at start; every later
		// append is new.
		cursor = ""
		if o.afterPass != nil {
			o.afterPass()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
