package daemon

import (
	"debug/buildinfo"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// fakeServeIdentity makes the test process itself look like a TSLink serve
// daemon to the product and argv checks; the kernel start time stays real.
func fakeServeIdentity(t *testing.T) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	origExe, origInfo, origArgs := processExecutable, readExecutableBuildInfo, processArguments
	t.Cleanup(func() { processExecutable, readExecutableBuildInfo, processArguments = origExe, origInfo, origArgs })
	processExecutable = func(int) (string, error) { return exe, nil }
	readExecutableBuildInfo = func(string) (*buildinfo.BuildInfo, error) {
		info := &buildinfo.BuildInfo{}
		info.Main.Path = processProductID
		return info, nil
	}
	processArguments = func(int) ([]string, error) { return []string{"tslink", "serve"}, nil }
}

func TestInstanceIDOfVerifiedDaemonMatchesItsOwnView(t *testing.T) {
	fakeServeIdentity(t)
	pidPath := filepath.Join(t.TempDir(), "tslink.pid")
	if err := WritePID(pidPath); err != nil {
		t.Fatal(err)
	}
	got, err := InstanceID(pidPath)
	if err != nil {
		t.Fatalf("InstanceID() = %v", err)
	}
	self, err := CurrentInstanceID()
	if err != nil || got != self {
		t.Fatalf("InstanceID() = %q, CurrentInstanceID() = %q, %v", got, self, err)
	}
	if ProvenStopped(pidPath) {
		t.Fatal("a verified live daemon was reported stopped")
	}
}

func TestInstanceIDRefusesUnverifiedEvidence(t *testing.T) {
	fakeServeIdentity(t)
	dir := t.TempDir()

	legacy := filepath.Join(dir, "legacy.pid")
	writeLegacyPIDFile(t, legacy, os.Getpid())

	stale := filepath.Join(dir, "stale.pid")
	if err := writeProcessIdentityAndPID(stale, processIdentityRecord{Version: processIdentityVersion, Product: processProductID, PID: os.Getpid(), StartUnixNano: 1}); err != nil {
		t.Fatal(err)
	}

	foreignVersion := filepath.Join(dir, "version.pid")
	start, err := processStartTime(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if err := writeProcessIdentityAndPID(foreignVersion, processIdentityRecord{Version: processIdentityVersion + 1, Product: processProductID, PID: os.Getpid(), StartUnixNano: start.UnixNano()}); err != nil {
		t.Fatal(err)
	}

	garbage := filepath.Join(dir, "garbage.pid")
	if err := os.WriteFile(garbage, []byte("not a pid\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for name, path := range map[string]string{"legacy": legacy, "stale start": stale, "future sidecar": foreignVersion, "garbage": garbage, "missing": filepath.Join(dir, "none.pid")} {
		if _, err := InstanceID(path); !errors.Is(err, ErrInstanceUnverified) {
			t.Errorf("%s: InstanceID() = %v, want ErrInstanceUnverified", name, err)
		}
	}
	// None of that is proof of a stopped daemon either: the process is live.
	for name, path := range map[string]string{"legacy": legacy, "stale start": stale, "garbage": garbage} {
		if ProvenStopped(path) {
			t.Errorf("%s: unverified live evidence was reported stopped", name)
		}
	}
}

func TestProvenStoppedNeedsPositiveEvidence(t *testing.T) {
	dir := t.TempDir()
	if !ProvenStopped(filepath.Join(dir, "absent.pid")) {
		t.Fatal("a missing PID file is not proven stopped")
	}
	exited := exec.Command(os.Args[0], "-test.run=^$")
	if err := exited.Run(); err != nil {
		t.Fatalf("helper run: %v", err)
	}
	dead := filepath.Join(dir, "dead.pid")
	writeLegacyPIDFile(t, dead, exited.Process.Pid)
	if runtime.GOOS != "windows" && !ProvenStopped(dead) {
		t.Fatal("a PID of an exited process is not proven stopped")
	}
	if _, err := InstanceID(dead); !errors.Is(err, ErrInstanceUnverified) {
		t.Fatalf("InstanceID(exited) = %v", err)
	}
}

func TestFormatInstanceIDDistinguishesRestarts(t *testing.T) {
	if FormatInstanceID(10, 1) == FormatInstanceID(10, 2) || FormatInstanceID(10, 1) == FormatInstanceID(11, 1) {
		t.Fatal("instance IDs collide across PID reuse or restart")
	}
}
