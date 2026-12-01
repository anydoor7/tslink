package cmd

import (
	"fmt"
	"slices"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/config"
	"github.com/anydoor7/tslink/internal/daemon"
	"github.com/anydoor7/tslink/internal/registry"
	tsRuntime "github.com/anydoor7/tslink/internal/runtime"
)

const (
	codeBlockPendingApply = "block_pending_apply"
	codeBlockSuperseded   = "block_superseded"
)

var (
	policyConfirmRuntimePathFn = config.RuntimeSnapshotPath
	policyConfirmLoadRuntimeFn = tsRuntime.Load
	policyConfirmInstanceIDFn  = daemon.InstanceID
	policyConfirmPIDPathFn     = config.PIDPath
	policyConfirmWaitFn        = func() time.Duration { return callerpolicy.ApplyConfirmWait }
	policyConfirmPollFn        = func() time.Duration { return 100 * time.Millisecond }
	policyConfirmNowFn         = time.Now
)

func blockPendingApplyError(revision uint64) error {
	return registry.CodedError{
		Code:    codeBlockPendingApply,
		Message: fmt.Sprintf("the change was saved as policy revision %d, but the running daemon has not confirmed applying it within %s", revision, callerpolicy.ApplyConfirmWait),
		Next:    []string{"tslink status", "tslink blocks list"},
	}
}

func blockSupersededError() error {
	return registry.CodedError{
		Code:    codeBlockSuperseded,
		Message: "the daemon applied a later change and removed this block before confirmation finished",
		Next:    []string{"tslink blocks list"},
	}
}

func blockExistsInRegistry(id string) (bool, error) {
	path, err := registryPathFn()
	if err != nil {
		return false, err
	}
	reg, _, err := registry.LoadForRuntime(path)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(reg.Blocks, func(b registry.Block) bool { return b.ID == id }), nil
}

// confirmPolicyWrite waits for the running daemon to publish policy_applied_revision
// ≥ revision. When blockID is set, the block must still exist or block_superseded
// is returned. daemonRunning false is a no-op: the caller reports daemon_not_running.
// The change is already saved: a snapshot that cannot be read or a daemon that
// cannot be identified is uncertain liveness, which keeps polling and ends as
// block_pending_apply, never as an error claiming nothing was written.
func confirmPolicyWrite(revision uint64, blockID string, daemonRunning bool) (message string, err error) {
	if !daemonRunning {
		return "", nil
	}
	pidPath, err := policyConfirmPIDPathFn()
	if err != nil {
		return "", err
	}
	runtimePath, err := policyConfirmRuntimePathFn()
	if err != nil {
		return "", err
	}
	deadline := policyConfirmNowFn().Add(policyConfirmWaitFn())
	poll := policyConfirmPollFn()

	check := func() (done bool, msg string, err error) {
		snapshot, snapErr := policyConfirmLoadRuntimeFn(runtimePath)
		if snapErr != nil || snapshot.Partial {
			return false, "", nil
		}
		liveID, idErr := policyConfirmInstanceIDFn(pidPath)
		if idErr != nil || snapshot.DaemonInstanceID != liveID {
			return false, "", nil
		}
		if snapshot.PolicyClosePending >= revision {
			return false, "", blockPendingApplyError(revision)
		}
		if snapshot.PolicyAppliedRevision >= revision {
			if blockID != "" {
				exists, existsErr := blockExistsInRegistry(blockID)
				if existsErr != nil {
					return false, "", existsErr
				}
				if !exists {
					return false, "", blockSupersededError()
				}
			}
			return true, fmt.Sprintf("The running daemon applied policy revision %d; matching connections are closed.", revision), nil
		}
		return false, "", nil
	}

	for policyConfirmNowFn().Before(deadline) {
		if done, msg, err := check(); done {
			return msg, nil
		} else if err != nil {
			return "", err
		}
		time.Sleep(poll)
	}
	if done, msg, err := check(); done {
		return msg, nil
	} else if err != nil {
		return "", err
	}
	return "", blockPendingApplyError(revision)
}
