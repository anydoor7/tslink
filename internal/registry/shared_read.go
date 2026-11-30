package registry

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/anydoor7/tslink/internal/atomicfile"
)

// Per-request gates read the registry on every request so a change applies
// to the next request without a node restart. Decoding and validating it
// (caller rules and their path prefixes most of all) costs far more than
// reading it, so the shared readers below decode a given content once, and
// skip even the read while the file is provably the one already decoded: the
// same file (inode or Windows file ID), size and modification time, observed
// before the read, and checked within sharedSnapshotTrust. Registry writes
// replace the file by rename, so every write is a new file; the trust bound
// caps how long a pathological identity collision could serve stale bytes.
//
// The returned registry is shared between concurrent requests and must be
// treated as read-only. Mutation paths never use these readers.

type sharedSnapshot struct {
	info    os.FileInfo // stat taken before the read that produced sum
	checked time.Time
	sum     [sha256.Size]byte
	reg     *Registry
	issues  []ServiceIssue
	err     error
}

// sharedSnapshotPaths bounds the memo; production reads one registry path.
const sharedSnapshotPaths = 16

// sharedSnapshotTrust is how long a stat match alone vouches for a snapshot.
const sharedSnapshotTrust = time.Second

// sharedStat returns the snapshot of path when its file is unchanged since a
// read within the trust window, and the stat to record with the next read.
func sharedStat(path string) (*sharedSnapshot, os.FileInfo) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil
	}
	// On Windows os.Stat records only the path and SameFile would load the
	// file ID later by reopening the path; pin it to the file stat saw.
	_ = os.SameFile(info, info)
	sharedSnapshots.mu.Lock()
	cached, ok := sharedSnapshots.entries[path]
	sharedSnapshots.mu.Unlock()
	if ok && cached.info != nil && time.Since(cached.checked) < sharedSnapshotTrust && os.SameFile(cached.info, info) && cached.info.Size() == info.Size() && cached.info.ModTime().Equal(info.ModTime()) {
		return &cached, info
	}
	return nil, info
}

var sharedSnapshots = struct {
	mu      sync.Mutex
	entries map[string]sharedSnapshot
}{entries: map[string]sharedSnapshot{}}

func sharedDecode(path string, info os.FileInfo, data []byte) (*Registry, []ServiceIssue, error) {
	sum := sha256.Sum256(data)
	sharedSnapshots.mu.Lock()
	cached, ok := sharedSnapshots.entries[path]
	if ok && cached.sum == sum {
		cached.info, cached.checked = info, time.Now()
		sharedSnapshots.entries[path] = cached
		sharedSnapshots.mu.Unlock()
		return cached.reg, cached.issues, cached.err
	}
	sharedSnapshots.mu.Unlock()
	reg, issues, err := decodeForRuntime(data)
	sharedSnapshots.mu.Lock()
	if _, known := sharedSnapshots.entries[path]; !known && len(sharedSnapshots.entries) >= sharedSnapshotPaths {
		clear(sharedSnapshots.entries)
	}
	sharedSnapshots.entries[path] = sharedSnapshot{info: info, checked: time.Now(), sum: sum, reg: reg, issues: issues, err: err}
	sharedSnapshots.mu.Unlock()
	return reg, issues, err
}

// SharedPreflight is Preflight over a read-only snapshot shared by every
// reader of the same content.
func SharedPreflight(path string) (*Registry, []ServiceIssue, error) {
	cached, info := sharedStat(path)
	if cached != nil {
		return cached.reg, cached.issues, registryLoadError(path, cached.err)
	}
	data, err := readRegistryBytes(path)
	if err != nil {
		return nil, nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil, fmt.Errorf("registry.json is empty: %s", path)
	}
	reg, issues, err := sharedDecode(path, info, data)
	return reg, issues, registryLoadError(path, err)
}

// SharedPortalPreflight is PortalPreflight over a read-only snapshot shared
// by every reader of the same content.
func SharedPortalPreflight(path string) (*Registry, []ServiceIssue, error) {
	cached, info := sharedStat(path)
	if cached != nil {
		return cached.reg, cached.issues, cached.err
	}
	var reg *Registry
	var issues []ServiceIssue
	err := atomicfile.ReadSettled(path, func() error {
		return retryRegistryFileOperation(func() error {
			data, err := readPortalRegistryOnce(path)
			if err != nil {
				return err
			}
			reg, issues, err = sharedDecode(path, info, data)
			return err
		})
	})
	return reg, issues, err
}
