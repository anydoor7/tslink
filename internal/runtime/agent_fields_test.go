package runtime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/registry"
)

// The fingerprints below were computed by the parent commit (v0.4 writer and
// fingerprint) for the same fixtures; schema-4 support must not move them.
func TestRegistryFingerprintOfV04FixturesUnchanged(t *testing.T) {
	want := map[string]string{
		"schema1.json": "sha256:fab7a83f3b444b99f6fb4187d55130eec202523a8e5086552ef0538d0856106a",
		"schema3.json": "sha256:0224ef946f3340b6569b9cdf908188800e0ba5096158d9ab322d2ac4889ae955",
	}
	for name, fp := range want {
		src, err := os.ReadFile(filepath.Join("..", "registry", "testdata", "v04", name))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "registry.json")
		if err := os.WriteFile(path, src, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := CurrentRegistryFingerprint(path)
		if err != nil || got != fp {
			t.Fatalf("%s: fingerprint %s, %v; want %s", name, got, err, fp)
		}
	}
}

func TestRegistryFingerprintCoversPolicyInputs(t *testing.T) {
	base := &registry.Registry{Services: []registry.Service{{Name: "a", Type: registry.TypeProxy, Target: "http://127.0.0.1:1"}}}
	baseFP, err := RegistryFingerprint(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	variants := map[string]func(*registry.Registry){
		"callers": func(r *registry.Registry) {
			r.Services[0].CallerMode = callerpolicy.CallerModeRules
			r.Services[0].Callers = []callerpolicy.Rule{{Principal: "tag:x", Methods: []string{"GET"}}}
		},
		"caller mode only": func(r *registry.Registry) { r.Services[0].CallerMode = callerpolicy.CallerModeRules },
		"blocks": func(r *registry.Registry) {
			r.Blocks = []registry.Block{{ID: "b_01J0000000000000000000000A", Kind: registry.BlockKindFreeze, Scope: registry.BlockScope{All: true}}}
		},
		"policy": func(r *registry.Registry) {
			r.Policy = &registry.Policy{PolicyRevision: 1, UpstreamDenyPorts: []int{9}}
		},
		"pools": func(r *registry.Registry) {
			r.Portal = &registry.PortalConfig{Gateway: &registry.GatewayConfig{Pools: []registry.RoutePool{{Name: "p", Generation: 1}}}}
		},
	}
	seen := map[string]string{baseFP: "base"}
	for name, mutate := range variants {
		reg := &registry.Registry{Services: append([]registry.Service(nil), base.Services...)}
		mutate(reg)
		fp, err := RegistryFingerprint(reg, nil)
		if err != nil {
			t.Fatal(err)
		}
		if other, dup := seen[fp]; dup {
			t.Errorf("%s fingerprints the same as %s", name, other)
		}
		seen[fp] = name
	}
}

func TestSnapshotAgentFieldsRoundTripAndOlderSnapshots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runtime.json")
	s := NewSnapshot(42, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), "sha256:x", time.Date(2030, 1, 1, 0, 0, 1, 0, time.UTC), nil)
	s.DaemonInstanceID = "pid:42/start:7"
	s.Capabilities = []string{callerpolicy.CapabilityCallers}
	s.PolicyAppliedRevision = 9
	s.PolicyClosePending = 10
	if err := Save(path, s); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.DaemonInstanceID != s.DaemonInstanceID || !got.HasCapability("callers") || got.HasCapability("blocks") || got.PolicyAppliedRevision != 9 || got.PolicyClosePending != 10 {
		t.Fatalf("agent fields lost: %+v", got)
	}

	// A snapshot from a daemon that predates the fields reads as no instance
	// and no capability, and a snapshot without them writes none of the keys.
	plain := NewSnapshot(42, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), "sha256:x", time.Date(2030, 1, 1, 0, 0, 1, 0, time.UTC), nil)
	data, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"daemon_instance_id", "capabilities", "policy_applied_revision", "policy_close_pending"} {
		if strings.Contains(string(data), key) {
			t.Errorf("an empty snapshot writes %q", key)
		}
	}
	var old Snapshot
	if err := json.Unmarshal(data, &old); err != nil {
		t.Fatal(err)
	}
	if old.DaemonInstanceID != "" || old.HasCapability("callers") || old.PolicyAppliedRevision != 0 {
		t.Fatalf("older snapshot read with claims: %+v", old)
	}
	var nilSnapshot *Snapshot
	if nilSnapshot.HasCapability("callers") {
		t.Fatal("a nil snapshot has a capability")
	}
}
