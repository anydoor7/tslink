package server

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/anydoor7/tslink/internal/atomicfile"
)

// clockHighwaterFile records the latest wall clock the daemon has seen. After
// the clock moves back -- a manual change, a bad NTP step, a restore from
// sleep with a wrong clock -- every deadline at or before the highwater has
// already passed, so a rule cannot come back to life.
const clockHighwaterFile = "clock-highwater.json"

// clockHighwaterInterval is how often the daemon persists its highwater and
// rechecks deadlines a sleeping machine's timers may have missed.
const clockHighwaterInterval = 30 * time.Second

type clockHighwaterState struct {
	Wall time.Time `json:"wall"`
}

// clockHighwater is the in-memory highwater, raised by every reading.
type clockHighwater struct {
	nanos atomic.Int64
}

// observe returns the effective time for deadline checks: now, or the
// highwater when the clock is behind it.
func (c *clockHighwater) observe(now time.Time) time.Time {
	n := now.UnixNano()
	for {
		hw := c.nanos.Load()
		if n <= hw {
			return time.Unix(0, hw).UTC()
		}
		if c.nanos.CompareAndSwap(hw, n) {
			return now
		}
	}
}

func (c *clockHighwater) value() time.Time {
	if n := c.nanos.Load(); n > 0 {
		return time.Unix(0, n).UTC()
	}
	return time.Time{}
}

// load raises the highwater to the persisted one. A missing file is a first
// start. An unreadable one is logged; deadlines then rest on the durable
// expired latches and the current clock alone.
func (c *clockHighwater) load(dir string) {
	data, err := atomicfile.ReadFile(filepath.Join(dir, clockHighwaterFile))
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var state clockHighwaterState
	if err == nil {
		err = json.Unmarshal(data, &state)
	}
	if err != nil {
		slog.Warn("clock highwater unreadable; deadlines use the current clock", "error", err)
		return
	}
	c.observe(state.Wall)
}

func (c *clockHighwater) persist(dir string) {
	hw := c.value()
	if hw.IsZero() {
		return
	}
	data, _ := json.Marshal(clockHighwaterState{Wall: hw})
	if err := atomicfile.WriteFileInExistingDir(filepath.Join(dir, clockHighwaterFile), append(data, '\n'), atomicfile.PrivateFileMode); err != nil {
		slog.Warn("clock highwater not persisted", "error", err)
	}
}
