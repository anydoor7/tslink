package cmd

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/config"
	"github.com/anydoor7/tslink/internal/daemon"
	"github.com/anydoor7/tslink/internal/output"
	"github.com/anydoor7/tslink/internal/registry"
	tsRuntime "github.com/anydoor7/tslink/internal/runtime"
	"github.com/anydoor7/tslink/internal/testenv"
)

type gateFakes struct {
	stopped    bool
	liveID     string
	liveErr    error
	snapshot   *tsRuntime.Snapshot
	snapErr    error
	lockCalled bool
}

// gateFakesMu orders lockCalled for writes that run the gate concurrently.
var gateFakesMu sync.Mutex

func installGateFakes(t *testing.T, f *gateFakes) {
	t.Helper()
	dir := t.TempDir()
	oldPath, oldLock, oldStopped, oldID, oldRuntimePath, oldLoad := capabilityGatePIDPathFn, capabilityGatePIDLockFn, capabilityGateProvenStoppedFn, capabilityGateInstanceIDFn, capabilityGateRuntimePathFn, capabilityGateLoadRuntimeFn
	t.Cleanup(func() {
		capabilityGatePIDPathFn, capabilityGatePIDLockFn, capabilityGateProvenStoppedFn, capabilityGateInstanceIDFn, capabilityGateRuntimePathFn, capabilityGateLoadRuntimeFn = oldPath, oldLock, oldStopped, oldID, oldRuntimePath, oldLoad
	})
	capabilityGatePIDPathFn = func() (string, error) { return filepath.Join(dir, "tslink.pid"), nil }
	capabilityGatePIDLockFn = func(path string, fn func() error) error {
		gateFakesMu.Lock()
		f.lockCalled = true
		gateFakesMu.Unlock()
		return daemon.WithPIDLock(path, fn)
	}
	capabilityGateProvenStoppedFn = func(string) bool { return f.stopped }
	capabilityGateInstanceIDFn = func(string) (string, error) { return f.liveID, f.liveErr }
	capabilityGateRuntimePathFn = func() (string, error) { return filepath.Join(dir, "runtime.json"), nil }
	capabilityGateLoadRuntimeFn = func(string) (*tsRuntime.Snapshot, error) { return f.snapshot, f.snapErr }
}

func TestCapabilityGateDecisionTable(t *testing.T) {
	all := callerpolicy.Capabilities()
	cases := []struct {
		name        string
		required    []string
		fakes       gateFakes
		wantWrite   bool
		wantCode    string
		wantStopped bool
		wantLock    bool
	}{
		{name: "nothing required writes without the gate", required: nil, fakes: gateFakes{liveErr: errors.New("unused")}, wantWrite: true},
		{name: "proven stopped writes", required: []string{"callers"}, fakes: gateFakes{stopped: true}, wantWrite: true, wantStopped: true, wantLock: true},
		{name: "unidentified daemon refuses", required: []string{"callers"}, fakes: gateFakes{liveErr: daemon.ErrInstanceUnverified}, wantCode: codeDaemonCapabilityUnverified, wantLock: true},
		{name: "unreadable runtime refuses", required: []string{"callers"}, fakes: gateFakes{liveID: "pid:1/start:1", snapErr: errors.New("missing")}, wantCode: codeDaemonCapabilityUnverified, wantLock: true},
		{name: "daemon without instance is too old", required: []string{"callers"}, fakes: gateFakes{liveID: "pid:1/start:1", snapshot: &tsRuntime.Snapshot{Capabilities: all}}, wantCode: codeDaemonUpgradeRequired, wantLock: true},
		{name: "snapshot of another instance refuses", required: []string{"callers"}, fakes: gateFakes{liveID: "pid:1/start:1", snapshot: &tsRuntime.Snapshot{DaemonInstanceID: "pid:1/start:0", Capabilities: all}}, wantCode: codeDaemonCapabilityUnverified, wantLock: true},
		{name: "this build advertises nothing", required: []string{"callers"}, fakes: gateFakes{liveID: "pid:1/start:1", snapshot: &tsRuntime.Snapshot{DaemonInstanceID: "pid:1/start:1"}}, wantCode: codeDaemonUpgradeRequired, wantLock: true},
		{name: "partial capability refuses", required: []string{"callers", "blocks"}, fakes: gateFakes{liveID: "pid:1/start:1", snapshot: &tsRuntime.Snapshot{DaemonInstanceID: "pid:1/start:1", Capabilities: []string{"callers"}}}, wantCode: codeDaemonUpgradeRequired, wantLock: true},
		{name: "every capability writes", required: []string{"callers", "blocks"}, fakes: gateFakes{liveID: "pid:1/start:1", snapshot: &tsRuntime.Snapshot{DaemonInstanceID: "pid:1/start:1", Capabilities: []string{"blocks", "callers"}}}, wantWrite: true, wantLock: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := c.fakes
			installGateFakes(t, &f)
			wrote := false
			outcome, err := withCapabilityGate(c.required, func() error { wrote = true; return nil })
			if wrote != c.wantWrite {
				t.Fatalf("write ran = %v, want %v (err %v)", wrote, c.wantWrite, err)
			}
			if got, _ := registry.ErrorCode(err); got != c.wantCode {
				t.Fatalf("code = %q, want %q (%v)", got, c.wantCode, err)
			}
			if outcome.DaemonNotRunning != c.wantStopped {
				t.Fatalf("DaemonNotRunning = %v, want %v", outcome.DaemonNotRunning, c.wantStopped)
			}
			if f.lockCalled != c.wantLock {
				t.Fatalf("PID lock taken = %v, want %v", f.lockCalled, c.wantLock)
			}
		})
	}
}

func TestCapabilityGateNamesOnlyMissingCapabilities(t *testing.T) {
	f := gateFakes{liveID: "pid:1/start:1", snapshot: &tsRuntime.Snapshot{DaemonInstanceID: "pid:1/start:1", Capabilities: []string{"callers"}}}
	installGateFakes(t, &f)
	_, err := withCapabilityGate([]string{"callers", "blocks", "upstream_deny"}, func() error { return nil })
	var coded registry.CodedError
	if !errors.As(err, &coded) || !strings.Contains(coded.Message, "blocks, upstream_deny") || strings.Contains(coded.Message, "callers,") {
		t.Fatalf("error = %v", err)
	}
	if len(coded.Next) == 0 || slices.Contains(coded.Next, "--force") {
		t.Fatalf("next = %v; the refusal names recovery steps and offers no force", coded.Next)
	}
	if got := output.ExitCode(err); got != output.ExitConflict {
		t.Fatalf("daemon_upgrade_required exits %d, want 4", got)
	}
}

// TestDaemonStartupWaitsForTheCapabilityGate: a stopped daemon that starts
// while the gate writes must register only after the write, and it builds
// its server (which loads the registry) only after registering. So the new
// daemon reads the policy just written, never the state before it.
func TestDaemonStartupWaitsForTheCapabilityGate(t *testing.T) {
	testenv.SetHome(t, t.TempDir())
	if err := config.EnsureDir(); err != nil {
		t.Fatal(err)
	}
	pidPath, err := config.PIDPath()
	if err != nil {
		t.Fatal(err)
	}
	oldWrite, oldRemove, oldRunning, oldNew, oldLock := serveWritePIDFn, serveRemovePIDFn, serveIsRunningFn, serveNewServerFn, serveWithPIDLockFn
	oldGateLock, oldGatePath, oldStopped := capabilityGatePIDLockFn, capabilityGatePIDPathFn, capabilityGateProvenStoppedFn
	t.Cleanup(func() {
		serveWritePIDFn, serveRemovePIDFn, serveIsRunningFn, serveNewServerFn, serveWithPIDLockFn = oldWrite, oldRemove, oldRunning, oldNew, oldLock
		capabilityGatePIDLockFn, capabilityGatePIDPathFn, capabilityGateProvenStoppedFn = oldGateLock, oldGatePath, oldStopped
	})
	// Both sides use the production lock on the same path.
	serveWithPIDLockFn = daemon.WithPIDLock
	capabilityGatePIDLockFn = daemon.WithPIDLock
	capabilityGatePIDPathFn = func() (string, error) { return pidPath, nil }
	capabilityGateProvenStoppedFn = func(string) bool { return true }

	var mu sync.Mutex
	var events []string
	record := func(e string) { mu.Lock(); events = append(events, e); mu.Unlock() }
	serveIsRunningFn = func(string) bool { return false }
	serveWritePIDFn = func(string) error { record("daemon-registered"); return nil }
	serveRemovePIDFn = func(string) {}
	errStop := errors.New("stop after construction")
	serveNewServerFn = func(string, string) (serverRunner, error) { record("daemon-loads-registry"); return nil, errStop }

	inWrite := make(chan struct{})
	release := make(chan struct{})
	daemonDone := make(chan error, 1)
	gateDone := make(chan error, 1)
	go func() {
		_, err := withCapabilityGate([]string{callerpolicy.CapabilityCallers}, func() error {
			close(inWrite)
			<-release
			record("gate-wrote")
			return nil
		})
		gateDone <- err
	}()
	<-inWrite
	go func() { daemonDone <- runForegroundWithOptions(pidPath, "", "", foregroundOptions{}) }()
	select {
	case err := <-daemonDone:
		t.Fatalf("daemon startup finished while the gate held the lock: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	mu.Lock()
	early := slices.Clone(events)
	mu.Unlock()
	if len(early) != 0 {
		t.Fatalf("daemon progressed while the gate held the lock: %v", early)
	}
	close(release)
	if err := <-gateDone; err != nil {
		t.Fatal(err)
	}
	if err := <-daemonDone; !errors.Is(err, errStop) {
		t.Fatalf("daemon startup = %v", err)
	}
	want := []string{"gate-wrote", "daemon-registered", "daemon-loads-registry"}
	if !slices.Equal(events, want) {
		t.Fatalf("order = %v, want %v", events, want)
	}
}
