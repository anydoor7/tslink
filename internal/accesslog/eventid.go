package accesslog

import (
	"crypto/rand"
	"fmt"
	"time"
)

// Event IDs are ULIDs: 48-bit Unix milliseconds then 80 random bits, in
// Crockford base32. The single store worker assigns them in append order, so
// lexical order is write order, even across restarts and wall-clock rollback.
const eventIDLen = 26

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

type eventID [16]byte

// eventIDs is owned by the store worker; it is never shared between goroutines.
type eventIDs struct {
	last eventID
	set  bool
}

// observe raises the floor to an ID already on disk.
func (g *eventIDs) observe(id eventID) {
	if !g.set || compareEventID(id, g.last) > 0 {
		g.last, g.set = id, true
	}
}

// next returns an ID strictly greater than every observed or issued ID.
func (g *eventIDs) next(now time.Time) (string, error) {
	var id eventID
	ms := uint64(now.UnixMilli())
	if g.set && ms <= g.last.millis() {
		// Same millisecond or clock rollback: keep the previous time and
		// increment the random part, as the monotonic ULID variant does.
		id = g.last
		if !id.increment() {
			return "", fmt.Errorf("access event id space exhausted")
		}
	} else {
		for i := 0; i < 6; i++ {
			id[i] = byte(ms >> (40 - 8*i))
		}
		if _, err := rand.Read(id[6:]); err != nil {
			return "", err
		}
	}
	g.last, g.set = id, true
	return id.String(), nil
}

func (id eventID) millis() uint64 {
	var ms uint64
	for i := 0; i < 6; i++ {
		ms = ms<<8 | uint64(id[i])
	}
	return ms
}

// Time is the write millisecond encoded in the ID.
func (id eventID) Time() time.Time { return time.UnixMilli(int64(id.millis())).UTC() }

// increment adds one to the random part; false on overflow.
func (id *eventID) increment() bool {
	for i := 15; i >= 6; i-- {
		id[i]++
		if id[i] != 0 {
			return true
		}
	}
	return false
}

func compareEventID(a, b eventID) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func (id eventID) String() string {
	var out [eventIDLen]byte
	// 128 bits as 26 base32 digits; the first digit carries the top 3 bits.
	var bits uint
	var acc uint32
	pos := eventIDLen - 1
	for i := 15; i >= 0; i-- {
		acc |= uint32(id[i]) << bits
		bits += 8
		for bits >= 5 {
			out[pos] = crockford[acc&31]
			acc >>= 5
			bits -= 5
			pos--
		}
	}
	out[0] = crockford[acc&31]
	return string(out[:])
}

// parseEventID accepts the canonical upper-case form only, so one event has
// exactly one cursor spelling.
func parseEventID(s string) (eventID, error) {
	var id eventID
	if len(s) != eventIDLen || s[0] > '7' {
		return id, fmt.Errorf("event_id must be a 26-character ULID")
	}
	var acc uint32
	var bits uint
	pos := 15
	for i := eventIDLen - 1; i >= 0; i-- {
		v := decodeCrockford(s[i])
		if v < 0 {
			return id, fmt.Errorf("event_id must be a 26-character ULID")
		}
		acc |= uint32(v) << bits
		bits += 5
		if bits >= 8 && pos >= 0 {
			id[pos] = byte(acc)
			acc >>= 8
			bits -= 8
			pos--
		}
	}
	return id, nil
}

var crockfordValue = func() (t [256]int8) {
	for i := range t {
		t[i] = -1
	}
	for i := 0; i < len(crockford); i++ {
		t[crockford[i]] = int8(i)
	}
	return t
}()

func decodeCrockford(c byte) int { return int(crockfordValue[c]) }

// ValidateEventID reports whether s is a canonical event ID cursor.
func ValidateEventID(s string) error {
	_, err := parseEventID(s)
	return err
}
