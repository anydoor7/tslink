package cmd

import (
	"fmt"
	"strings"

	"github.com/anydoor7/tslink/internal/config"
	"github.com/anydoor7/tslink/internal/daemon"
	"github.com/anydoor7/tslink/internal/registry"
	tsRuntime "github.com/anydoor7/tslink/internal/runtime"
)

const (
	codeDaemonUpgradeRequired      = "daemon_upgrade_required"
	codeDaemonCapabilityUnverified = "daemon_capability_unverified"
)

// The capability gate's seams. The PID lock is the lock a starting daemon
// takes to register itself before it applies any registry state, so holding it
// across the check and the write closes the window in which a stopped daemon
// starts and reads policy it cannot enforce.
var (
	capabilityGatePIDPathFn       = config.PIDPath
	capabilityGatePIDLockFn       = daemon.WithPIDLock
	capabilityGateProvenStoppedFn = daemon.ProvenStopped
	capabilityGateInstanceIDFn    = daemon.InstanceID
	capabilityGateRuntimePathFn   = config.RuntimeSnapshotPath
	capabilityGateLoadRuntimeFn   = tsRuntime.Load
)

type capabilityGateOutcome struct {
	// DaemonNotRunning is set when the write happened while the daemon was
	// proven stopped; its next start loads the policy before any listener.
	DaemonNotRunning bool
}

// withCapabilityGate runs write only when no running daemon could be handed a
// registry field whose enforcement it lacks. required lists the callerpolicy
// capabilities the written registry needs (registry.RequiredCapabilities);
// none means write runs directly, exactly as before the gate existed. There
// is deliberately no force flag: an older daemon that cannot read the result
// keeps serving private nodes on its previous policy.
//
// write must not start or wait for a daemon: daemon startup needs the same
// lock. A registry whose schema 4 content needs no capability (a policy
// section alone) passes without the lock.
func withCapabilityGate(required []string, write func() error) (capabilityGateOutcome, error) {
	if len(required) == 0 {
		return capabilityGateOutcome{}, write()
	}
	pidPath, err := capabilityGatePIDPathFn()
	if err != nil {
		return capabilityGateOutcome{}, err
	}
	var outcome capabilityGateOutcome
	err = capabilityGatePIDLockFn(pidPath, func() error {
		if capabilityGateProvenStoppedFn(pidPath) {
			outcome.DaemonNotRunning = true
			return write()
		}
		if err := checkDaemonCapabilities(pidPath, required); err != nil {
			return err
		}
		return write()
	})
	return outcome, err
}

func checkDaemonCapabilities(pidPath string, required []string) error {
	liveID, err := capabilityGateInstanceIDFn(pidPath)
	if err != nil {
		return daemonCapabilityUnverified(fmt.Sprintf("the running daemon could not be identified (%v)", err))
	}
	runtimePath, err := capabilityGateRuntimePathFn()
	if err != nil {
		return err
	}
	snapshot, err := capabilityGateLoadRuntimeFn(runtimePath)
	if err != nil {
		return daemonCapabilityUnverified(fmt.Sprintf("the daemon runtime snapshot is unreadable (%v)", err))
	}
	switch snapshot.DaemonInstanceID {
	case liveID:
	case "":
		// A daemon that does not publish its instance publishes no
		// capability either: it predates them.
		return daemonUpgradeRequired(required)
	default:
		return daemonCapabilityUnverified("the runtime snapshot was written by a different daemon instance")
	}
	var missing []string
	for _, name := range required {
		if !snapshot.HasCapability(name) {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return daemonUpgradeRequired(missing)
	}
	return nil
}

func daemonUpgradeRequired(missing []string) error {
	return registry.CodedError{
		Code:    codeDaemonUpgradeRequired,
		Message: fmt.Sprintf("the running TSLink daemon does not enforce %s; the change was not written", strings.Join(missing, ", ")),
		Next:    []string{"tslink doctor", "tslink stop", "tslink install"},
	}
}

func daemonCapabilityUnverified(why string) error {
	return registry.CodedError{
		Code:    codeDaemonCapabilityUnverified,
		Message: fmt.Sprintf("cannot confirm the daemon enforces this change: %s; the change was not written", why),
		Next:    []string{"tslink status", "tslink doctor"},
	}
}
