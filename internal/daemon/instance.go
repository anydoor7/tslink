package daemon

import (
	"errors"
	"fmt"
	"os"
)

// ErrInstanceUnverified means the PID file does not name a live daemon whose
// identity sidecar matches the process: the caller can neither trust the
// daemon's runtime claims nor treat it as stopped.
var ErrInstanceUnverified = errors.New("daemon instance identity is unverified")

// FormatInstanceID names one daemon process instance: its PID and its kernel
// start time. A restarted daemon, or a reused PID, gets a different ID.
func FormatInstanceID(pid int, startUnixNano int64) string {
	return fmt.Sprintf("pid:%d/start:%d", pid, startUnixNano)
}

// CurrentInstanceID is the calling process's instance ID, computed the same
// way WritePID records the identity sidecar.
func CurrentInstanceID() (string, error) {
	pid := os.Getpid()
	started, err := processStartTime(pid)
	if err != nil {
		return "", fmt.Errorf("inspect current process start time: %w", err)
	}
	return FormatInstanceID(pid, started.UnixNano()), nil
}

// InstanceID returns the instance ID of the live daemon named by pidPath. It
// accepts only a current-version identity sidecar that matches the running
// TSLink serve process; the legacy evidence bridge that keeps IsRunning
// conservative is not enough to trust what a daemon publishes.
func InstanceID(pidPath string) (string, error) {
	pid, err := ReadPID(pidPath)
	if err != nil || pid <= 0 {
		return "", fmt.Errorf("%w: unreadable PID file", ErrInstanceUnverified)
	}
	if inspectProcessLiveness(pid) != processLivenessAlive {
		return "", fmt.Errorf("%w: process %d liveness is not proven", ErrInstanceUnverified, pid)
	}
	record, err := readProcessIdentity(pidPath)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInstanceUnverified, err)
	}
	if err := verifyRecordedProcessIdentity(pid, record); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInstanceUnverified, err)
	}
	return FormatInstanceID(pid, record.StartUnixNano), nil
}

// ProvenStopped reports true only with positive evidence that no daemon owns
// pidPath: no PID file, a PID that is conclusively absent, or a PID that
// provably belongs to another program. Unknown liveness is not stopped.
func ProvenStopped(pidPath string) bool {
	return IsPIDFileMissing(pidPath) || IsProcessAbsentFromPIDFile(pidPath) || IsForeignProcessFromPIDFile(pidPath)
}
