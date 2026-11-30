package server

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/config"
	"github.com/anydoor7/tslink/internal/daemon"
	"github.com/anydoor7/tslink/internal/registry"
	runtimesnapshot "github.com/anydoor7/tslink/internal/runtime"
	"github.com/anydoor7/tslink/internal/testenv"
)

// A capability is advertised only by the change that completes its
// enforcement; every advertised name must be a defined one. This build
// enforces caller rules and nothing else.
func TestAdvertisedCapabilitiesOnlyNameDefinedCapabilities(t *testing.T) {
	for _, name := range advertisedCapabilities() {
		if !callerpolicy.KnownCapability(name) {
			t.Fatalf("advertised capability %q is not defined by callerpolicy", name)
		}
	}
	if got := advertisedCapabilities(); len(got) != 1 || got[0] != callerpolicy.CapabilityCallers {
		t.Fatalf("advertisedCapabilities() = %v; this build enforces callers only", got)
	}
}

func TestRuntimeSnapshotPublishesDaemonInstanceAndCapabilities(t *testing.T) {
	testenv.SetHome(t, t.TempDir())
	if err := config.EnsureDir(); err != nil {
		t.Fatal(err)
	}
	s, err := New("key", "")
	if err != nil {
		t.Fatal(err)
	}
	want, err := daemon.CurrentInstanceID()
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.writeRuntimeSnapshotLocked("sha256:test", true)
	s.mu.Unlock()
	path, err := config.RuntimeSnapshotPath()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := runtimesnapshot.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.DaemonInstanceID != want {
		t.Fatalf("daemon_instance_id = %q, want %q", snapshot.DaemonInstanceID, want)
	}
	if len(snapshot.Capabilities) != len(advertisedCapabilities()) {
		t.Fatalf("capabilities = %v, want %v", snapshot.Capabilities, advertisedCapabilities())
	}
	if snapshot.PolicyAppliedRevision != 0 || snapshot.PolicyClosePending != 0 {
		t.Fatalf("a daemon without a policy applier published applied revisions: %+v", snapshot)
	}
}

// TestSyncNodes_NewerRegistrySchemaClosesOnlyFunnel pins what a daemon does
// with a registry written by a newer release than it understands: the reload
// is globally invalid, so it closes Funnel listeners and keeps serving
// private nodes on the policy it loaded before. A v0.4 daemon meets schema 4
// exactly so, which is why the CLI must refuse to write caller policy to a
// daemon that does not advertise the matching capability.
func TestSyncNodes_NewerRegistrySchemaClosesOnlyFunnel(t *testing.T) {
	testenv.SetHome(t, t.TempDir())
	if err := config.EnsureDir(); err != nil {
		t.Fatal(err)
	}
	regPath := writeRegistry(t, nil)
	s, err := New("key", "")
	if err != nil {
		t.Fatal(err)
	}
	publicListener := &fakeListener{}
	privateListener := &fakeListener{}
	s.nodes["public-app"] = &ServiceNode{service: registry.Service{Name: "public-app", Type: registry.TypeProxy, Funnel: true}, funnelListenerActive: true, listener: publicListener, cancel: func() {}}
	s.nodes["private-app"] = &ServiceNode{service: registry.Service{Name: "private-app", Type: registry.TypeProxy}, listener: privateListener, cancel: func() {}}
	newer := `{"schema_version":5,"services":[{"name":"private-app","type":"proxy","target":"http://127.0.0.1:1","created_at":"2030-01-01T00:00:00Z","isolate_from":["tag:agent"]}]}`
	if err := os.WriteFile(regPath, []byte(newer), 0o600); err != nil {
		t.Fatal(err)
	}
	oldSettle := registrySettleDelay
	registrySettleDelay = time.Millisecond
	t.Cleanup(func() { registrySettleDelay = oldSettle })

	if err := s.syncNodes(context.Background()); err == nil {
		t.Fatal("syncNodes() accepted a newer registry schema")
	}
	if !publicListener.closed.Load() || s.nodeRunning("public-app") {
		t.Fatal("the Funnel listener survived a registry the daemon cannot read")
	}
	if privateListener.closed.Load() || !s.nodeRunning("private-app") {
		t.Fatal("the private node stopped; the documented behaviour is that it keeps its previous policy")
	}
	snapshotPath, _ := config.RuntimeSnapshotPath()
	snapshot, err := runtimesnapshot.Load(snapshotPath)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.GlobalError == nil || snapshot.GlobalError.Code != registry.CodeRegistryReloadInvalid {
		t.Fatalf("global error = %+v", snapshot.GlobalError)
	}
	s.closeAllNodes()
}

// A build that reads schema 4 refuses a registry needing enforcement it does
// not have -- blocks, here -- at startup and on reload instead of serving it
// as if the field were absent.
func TestSyncNodes_UnenforcedPolicyFailsClosed(t *testing.T) {
	testenv.SetHome(t, t.TempDir())
	if err := config.EnsureDir(); err != nil {
		t.Fatal(err)
	}
	regPath := writeRegistry(t, nil)
	s, err := New("key", "")
	if err != nil {
		t.Fatal(err)
	}
	publicListener := &fakeListener{}
	s.nodes["public-app"] = &ServiceNode{service: registry.Service{Name: "public-app", Type: registry.TypeProxy, Funnel: true}, funnelListenerActive: true, listener: publicListener, cancel: func() {}}
	rules := `{"schema_version":4,"services":[{"name":"docs","type":"proxy","target":"http://127.0.0.1:1","created_at":"2030-01-01T00:00:00Z"}],"policy":{"policy_revision":1},"blocks":[` + testBlockJSON + `]}`
	if err := os.WriteFile(regPath, []byte(rules), 0o600); err != nil {
		t.Fatal(err)
	}
	oldSettle := registrySettleDelay
	registrySettleDelay = time.Millisecond
	t.Cleanup(func() { registrySettleDelay = oldSettle })
	if err := s.syncNodes(context.Background()); err == nil || !strings.Contains(err.Error(), "blocks") {
		t.Fatalf("syncNodes() = %v, want refusal naming the blocks capability", err)
	}
	if s.nodeRunning("docs") {
		t.Fatal("a service under an unenforced block was started")
	}
	if !publicListener.closed.Load() {
		t.Fatal("the Funnel listener survived an unenforceable registry")
	}
	if unenforcedPolicyError(&registry.Registry{Policy: &registry.Policy{PolicyRevision: 3}}) != nil {
		t.Fatal("a policy section without enforced fields was refused")
	}
	s.closeAllNodes()
}

const testBlockJSON = `{"id":"b_01J0000000000000000000000A","kind":"isolate","principal":"tag:agent-x","scope":{"apps":["docs"]},"reason":"runaway loop","by":"owner@example.com","revision":1,"created_at":"2030-01-01T00:00:00Z"}`
