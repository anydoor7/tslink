package registry

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
)

var agentT0 = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

func writeAgentRegistry(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "registry.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func saveLocked(t *testing.T, path string, reg *Registry) error {
	t.Helper()
	return withLock(path, func() error { return save(path, reg) })
}

func codeOf(err error) string {
	code, _ := ErrorCode(err)
	return code
}

// TestV04FixturesRoundTripByteIdentical: registries written by v0.4 keep
// their exact bytes through a v0.5 read and write. The fixtures were saved
// by the parent commit's writer.
func TestV04FixturesRoundTripByteIdentical(t *testing.T) {
	for _, name := range []string{"schema1.json", "schema3.json", "../parent-955b394-people.json"} {
		src, err := os.ReadFile(filepath.Join("testdata", "v04", name))
		if err != nil {
			t.Fatal(err)
		}
		path := writeAgentRegistry(t, src)
		reg, err := Load(path)
		if err != nil {
			t.Fatalf("%s: Load() = %v", name, err)
		}
		if hasAgentFields(reg) || len(RequiredCapabilities(reg)) != 0 {
			t.Fatalf("%s: a v0.4 registry reports schema-4 fields", name)
		}
		if err := saveLocked(t, path, reg); err != nil {
			t.Fatalf("%s: save() = %v", name, err)
		}
		got, _ := os.ReadFile(path)
		if !bytes.Equal(got, src) {
			t.Fatalf("%s: round trip changed bytes:\n%s", name, got)
		}
	}
}

func agentService() Service {
	return Service{
		Name: "docs", Type: TypeProxy, Target: "http://127.0.0.1:3000", Tags: []string{"tag:tsmain"},
		AllowedUsers: []string{"alice@example.com"}, CreatedAt: agentT0,
		Callers: []callerpolicy.Rule{
			{Principal: "tag:agent-review", Methods: []string{"GET", "HEAD"}, PathPrefixes: []string{"/api/"}, Note: "review agents"},
			{Principal: "node:nAAAA1CNTRL", Methods: []string{"POST"}, PathPrefixes: []string{"/upload/"}, Rate: "5/s", Burst: 10, MaxConcurrent: 2},
		},
		CallerMode:   callerpolicy.CallerModeRules,
		MachineNodes: []string{"node:nAAAA1CNTRL"},
	}
}

func TestSchema4RoundTripAndFallback(t *testing.T) {
	path := writeAgentRegistry(t, []byte(`{"schema_version":1,"services":[]}`))
	reg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	reg.Services = []Service{agentService()}
	if err := saveLocked(t, path, reg); err != nil {
		t.Fatalf("save(schema 4) = %v", err)
	}
	first, _ := os.ReadFile(path)
	if !bytes.Contains(first, []byte(`"schema_version": 4`)) {
		t.Fatalf("caller rules were not written as schema 4:\n%s", first)
	}
	again, err := Load(path)
	if err != nil {
		t.Fatalf("Load(schema 4) = %v", err)
	}
	if err := saveLocked(t, path, again); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(path)
	if !bytes.Equal(first, second) {
		t.Fatalf("schema 4 round trip changed bytes:\n%s\n---\n%s", first, second)
	}
	if got := again.Services[0].Callers; len(got) != 2 || got[1].Rate != "5/s" || got[0].PathPrefixes[0] != "/api/" {
		t.Fatalf("callers lost on reload: %+v", got)
	}

	// Clearing the rules keeps rules mode and machine nodes: still schema 4.
	again.Services[0].Callers = nil
	if err := saveLocked(t, path, again); err != nil {
		t.Fatal(err)
	}
	cleared, err := Load(path)
	if err != nil || cleared.SchemaVersion != AgentRegistrySchemaVersion || cleared.Services[0].CallerMode != callerpolicy.CallerModeRules || len(cleared.Services[0].MachineNodes) != 1 {
		t.Fatalf("clearing rules relaxed the enforcement mode: %+v, %v", cleared, err)
	}

	// Every schema-4 field gone: back to the minimal older version.
	cleared.Services[0].CallerMode = ""
	cleared.Services[0].MachineNodes = nil
	if err := saveLocked(t, path, cleared); err != nil {
		t.Fatal(err)
	}
	back, err := Load(path)
	if err != nil || back.SchemaVersion != LegacyRegistrySchemaVersion {
		t.Fatalf("fallback schema = %v, %v; want 1", back, err)
	}
}

func TestSchema4FallbackKeepsGatewayVersion(t *testing.T) {
	src, _ := os.ReadFile(filepath.Join("testdata", "v04", "schema3.json"))
	path := writeAgentRegistry(t, src)
	reg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	reg.Policy = &Policy{PolicyRevision: 1, UpstreamDenyPorts: []int{9}}
	if err := saveLocked(t, path, reg); err != nil {
		t.Fatal(err)
	}
	if got, _ := Load(path); got.SchemaVersion != AgentRegistrySchemaVersion {
		t.Fatalf("policy did not raise the schema: %d", got.SchemaVersion)
	}
	reg.Policy = nil
	if err := saveLocked(t, path, reg); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, src) {
		t.Fatalf("clearing schema-4 fields did not restore the v0.4 bytes:\n%s", got)
	}
}

func TestSchemaVersionsAcceptedAndRefused(t *testing.T) {
	for _, v := range []int{0, 1, 2, 3, 4} {
		path := writeAgentRegistry(t, []byte(`{"schema_version":`+itoa(v)+`,"services":[]}`))
		if _, err := Load(path); err != nil {
			t.Errorf("schema_version %d refused: %v", v, err)
		}
	}
	for _, v := range []int{5, 99, -1} {
		path := writeAgentRegistry(t, []byte(`{"schema_version":`+itoa(v)+`,"services":[]}`))
		_, err := Load(path)
		if err == nil || !strings.Contains(err.Error(), "unsupported registry schema_version") {
			t.Errorf("schema_version %d = %v, want unsupported", v, err)
		}
	}
}

func itoa(v int) string { b, _ := json.Marshal(v); return string(b) }

func TestAgentFieldsUnderOlderSchemaRefused(t *testing.T) {
	docs := map[string]string{
		"callers":  `{"schema_version":3,"services":[{"name":"a","type":"proxy","target":"http://127.0.0.1:1","created_at":"2030-01-01T00:00:00Z","caller_mode":"rules"}]}`,
		"policy":   `{"schema_version":1,"services":[],"policy":{"policy_revision":1}}`,
		"blocks":   `{"schema_version":2,"services":[],"policy":{"policy_revision":1},"blocks":[{"id":"b_01J0000000000000000000000A","kind":"freeze","scope":{"all":true},"reason":"x","by":"owner","revision":1,"created_at":"2030-01-01T00:00:00Z"}]}`,
		"isolated": `{"schema_version":1,"services":[{"name":"a","type":"tcp","target":"127.0.0.1:1","created_at":"2030-01-01T00:00:00Z","caller_mode":"rules"}]}`,
	}
	for name, doc := range docs {
		_, err := Load(writeAgentRegistry(t, []byte(doc)))
		if codeOf(err) != CodeInvalidPolicy {
			t.Errorf("%s: Load() = %v, want %s", name, err, CodeInvalidPolicy)
		}
	}
}

func TestSchema4StrictDecoding(t *testing.T) {
	docs := map[string]string{
		"rule key":   `{"schema_version":4,"services":[{"name":"a","type":"proxy","target":"http://127.0.0.1:1","created_at":"2030-01-01T00:00:00Z","caller_mode":"rules","callers":[{"principal":"tag:x","methods":["GET"],"paths":["/"]}]}]}`,
		"block key":  `{"schema_version":4,"services":[],"policy":{"policy_revision":1},"blocks":[{"id":"b_01J0000000000000000000000A","kind":"freeze","scope":{"all":true},"reason":"x","by":"o","revision":1,"created_at":"2030-01-01T00:00:00Z","force":true}]}`,
		"scope key":  `{"schema_version":4,"services":[],"policy":{"policy_revision":1},"blocks":[{"id":"b_01J0000000000000000000000A","kind":"freeze","scope":{"everything":true},"reason":"x","by":"o","revision":1,"created_at":"2030-01-01T00:00:00Z"}]}`,
		"policy key": `{"schema_version":4,"services":[],"policy":{"policy_revision":1,"wake_ports":[1]}}`,
		"pool key":   `{"schema_version":4,"services":[],"portal":{"enabled":true,"hostname":"door","owner":"o@example.com","gateway":{"enabled":true,"ports":{"from":8443,"to":8499},"pools":[{"name":"p","generation":1,"ports":{"from":9000,"to":9009},"targets":["local:7000"],"max_leases":1,"max_leases_per_lessee":1,"max_ttl":"1h","default_ttl":"1h","funnel":true}]}}}`,
	}
	for name, doc := range docs {
		path := writeAgentRegistry(t, []byte(doc))
		reg, issues, err := LoadForRuntime(path)
		if err == nil && len(issues) == 0 {
			t.Errorf("%s: unknown key accepted: %+v", name, reg)
		}
		if _, err := loadForMutation(path); err == nil {
			t.Errorf("%s: a mutation loader accepted an unknown key", name)
		}
	}
}

func TestInvalidCallersIsolateOnlyThatService(t *testing.T) {
	bad := map[string]string{
		"rules without mode":   `"callers":[{"principal":"tag:x","methods":["GET"]}]`,
		"node not recorded":    `"caller_mode":"rules","callers":[{"principal":"node:nB","methods":["GET"]}]`,
		"star without ack":     `"caller_mode":"rules","callers":[{"principal":"tag:x","methods":["*"]}]`,
		"noncanonical prefix":  `"caller_mode":"rules","callers":[{"principal":"tag:x","methods":["GET"],"path_prefixes":["/a/%2e%2e/"]}]`,
		"legacy tag conflict":  `"caller_mode":"rules","allowed_users":["tag:old"]`,
		"machine without mode": `"machine_nodes":["node:nB"]`,
	}
	for name, fields := range bad {
		doc := `{"schema_version":4,"services":[` +
			`{"name":"bad","type":"proxy","target":"http://127.0.0.1:1","created_at":"2030-01-01T00:00:00Z",` + fields + `},` +
			`{"name":"good","type":"proxy","target":"http://127.0.0.1:2","created_at":"2030-01-01T00:00:00Z"}]}`
		path := writeAgentRegistry(t, []byte(doc))
		reg, issues, err := LoadForRuntime(path)
		if err != nil {
			t.Errorf("%s: global failure %v, want only the bad service isolated", name, err)
			continue
		}
		if len(issues) != 1 || issues[0].Name != "bad" || len(reg.Services) != 1 || reg.Services[0].Name != "good" {
			t.Errorf("%s: issues=%v services=%v", name, issues, reg.Services)
			continue
		}
		want := CodeInvalidCallerRule
		if name == "legacy tag conflict" {
			want = CodeCallerRulesLegacyTagConflict
		}
		if got := codeOf(issues[0].Err); got != want {
			t.Errorf("%s: code %q, want %q (%v)", name, got, want, issues[0].Err)
		}
	}
}

func TestCallersRefusedOnTCPAndAtWrite(t *testing.T) {
	svc := agentService()
	svc.Type, svc.Target = TypeTCP, "127.0.0.1:22"
	if codeOf(ValidateService(svc)) != CodeInvalidCallerRule {
		t.Fatal("caller rules accepted on a tcp service")
	}
	// The write boundary refuses what a reader would refuse, whatever the
	// mutation path was.
	path := writeAgentRegistry(t, []byte(`{"schema_version":1,"services":[]}`))
	reg, _ := Load(path)
	conflict := agentService()
	conflict.AllowedUsers = append(conflict.AllowedUsers, "tag:legacy")
	reg.Services = []Service{conflict}
	if err := saveLocked(t, path, reg); codeOf(err) != CodeCallerRulesLegacyTagConflict {
		t.Fatalf("save() = %v, want legacy tag conflict", err)
	}
	unrecorded := agentService()
	unrecorded.MachineNodes = nil
	reg.Services = []Service{unrecorded}
	if err := saveLocked(t, path, reg); codeOf(err) != CodeInvalidCallerRule {
		t.Fatalf("save() = %v, want invalid_caller_rule for an unrecorded node principal", err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, []byte(`{"schema_version":1,"services":[]}`)) {
		t.Fatalf("a refused write changed the file: %s", got)
	}
}

func validBlock() Block {
	return Block{ID: "b_01J0000000000000000000000A", Kind: BlockKindIsolate, Principal: "tag:agent-x", Scope: BlockScope{Apps: []string{"docs"}}, Reason: "runaway loop", By: "owner@example.com", Revision: 1, CreatedAt: agentT0}
}

func TestValidateBlocksTable(t *testing.T) {
	later := agentT0.Add(time.Hour)
	earlier := agentT0.Add(-time.Hour)
	policy := &Policy{PolicyRevision: 3}
	cases := []struct {
		name   string
		mutate func(*Block)
		ok     bool
	}{
		{"isolate app", func(*Block) {}, true},
		{"isolate node", func(b *Block) { b.Principal = "node:nX1" }, true},
		{"freeze all", func(b *Block) { b.Kind = BlockKindFreeze; b.Principal = ""; b.Scope = BlockScope{All: true} }, true},
		{"pools and apps", func(b *Block) { b.Scope = BlockScope{Apps: []string{"a"}, Pools: []string{"p"}} }, true},
		{"expiring", func(b *Block) { b.ExpiresAt = &later }, true},
		{"revision at head", func(b *Block) { b.Revision = 3 }, true},
		{"bad id", func(b *Block) { b.ID = "b_1" }, false},
		{"lowercase ulid", func(b *Block) { b.ID = "b_01j0000000000000000000000a" }, false},
		{"unknown kind", func(b *Block) { b.Kind = "drop" }, false},
		{"isolate without principal", func(b *Block) { b.Principal = "" }, false},
		{"isolate login", func(b *Block) { b.Principal = "alice@example.com" }, false},
		{"freeze with principal", func(b *Block) { b.Kind = BlockKindFreeze }, false},
		{"empty scope", func(b *Block) { b.Scope = BlockScope{} }, false},
		{"all with apps", func(b *Block) { b.Scope = BlockScope{All: true, Apps: []string{"a"}} }, false},
		{"bad app", func(b *Block) { b.Scope = BlockScope{Apps: []string{"Bad"}} }, false},
		{"repeated app", func(b *Block) { b.Scope = BlockScope{Apps: []string{"a", "a"}} }, false},
		{"empty reason", func(b *Block) { b.Reason = " " }, false},
		{"long reason", func(b *Block) { b.Reason = strings.Repeat("r", callerpolicy.MaxReasonRunes+1) }, false},
		{"control reason", func(b *Block) { b.Reason = "a\x1bb" }, false},
		{"no actor", func(b *Block) { b.By = "" }, false},
		{"no created_at", func(b *Block) { b.CreatedAt = time.Time{} }, false},
		{"expiry before creation", func(b *Block) { b.ExpiresAt = &earlier }, false},
		{"zero revision", func(b *Block) { b.Revision = 0 }, false},
		{"revision beyond policy", func(b *Block) { b.Revision = 4 }, false},
	}
	for _, c := range cases {
		b := validBlock()
		c.mutate(&b)
		err := validateBlocks([]Block{b}, policy)
		if (err == nil) != c.ok {
			t.Errorf("%s: validateBlocks() = %v, want ok=%v", c.name, err, c.ok)
		}
		if err != nil && codeOf(err) != CodeInvalidPolicy {
			t.Errorf("%s: code %q", c.name, codeOf(err))
		}
	}
	if validateBlocks([]Block{validBlock()}, nil) == nil {
		t.Error("a block without a policy revision was accepted")
	}
	if validateBlocks([]Block{validBlock(), validBlock()}, policy) == nil {
		t.Error("duplicate block ids accepted")
	}
}

func TestPolicyValidationAndUpstreamDeny(t *testing.T) {
	for _, p := range []*Policy{{PolicyRevision: 0}, {PolicyRevision: 1, UpstreamDenyPorts: []int{0}}, {PolicyRevision: 1, UpstreamDenyPorts: []int{65536}}, {PolicyRevision: 1, UpstreamDenyPorts: []int{9, 9}}} {
		if codeOf(validatePolicy(p)) != CodeInvalidPolicy {
			t.Errorf("validatePolicy(%+v) accepted", p)
		}
	}
	deny := &Policy{PolicyRevision: 1, UpstreamDenyPorts: []int{3000, 443, 22}}
	hit := []Service{
		{Name: "a", Type: TypeProxy, Target: "http://127.0.0.1:3000"},
		{Name: "b", Type: TypeProxy, Target: "HTTPS://example.ts.net"},
		{Name: "c", Type: TypeTCP, Target: "127.0.0.1:22"},
	}
	for _, svc := range hit {
		if codeOf(policyServiceError(deny, svc)) != CodeUpstreamPortDenied {
			t.Errorf("%s: denied port accepted", svc.Name)
		}
	}
	miss := []Service{{Name: "d", Type: TypeProxy, Target: "http://127.0.0.1:3001"}, {Name: "e", Type: TypeFile, Path: "/srv"}}
	for _, svc := range miss {
		if err := policyServiceError(deny, svc); err != nil {
			t.Errorf("%s: %v", svc.Name, err)
		}
	}
	doc := `{"schema_version":4,"policy":{"policy_revision":2,"upstream_deny_ports":[3000]},"services":[` +
		`{"name":"hit","type":"proxy","target":"http://127.0.0.1:3000","created_at":"2030-01-01T00:00:00Z"},` +
		`{"name":"ok","type":"proxy","target":"http://127.0.0.1:3001","created_at":"2030-01-01T00:00:00Z"}]}`
	reg, issues, err := LoadForRuntime(writeAgentRegistry(t, []byte(doc)))
	if err != nil || len(issues) != 1 || issues[0].Name != "hit" || codeOf(issues[0].Err) != CodeUpstreamPortDenied || len(reg.Services) != 1 {
		t.Fatalf("deny conflict at read: reg=%v issues=%v err=%v", reg, issues, err)
	}
	path := writeAgentRegistry(t, []byte(`{"schema_version":1,"services":[]}`))
	write, _ := Load(path)
	write.Services = []Service{hit[0]}
	write.Services[0].CreatedAt = agentT0
	write.Policy = deny
	if codeOf(saveLocked(t, path, write)) != CodeUpstreamPortDenied {
		t.Fatal("a write combining a target with a policy that denies its port was accepted")
	}
}

func validPool() RoutePool {
	return RoutePool{Name: "previews", Generation: 7, Ports: GatewayPorts{From: 9000, To: 9199},
		Targets:   []string{"local:7000-7999", "remote:tag:devbox:3000-3999", "local:8080"},
		Callers:   []callerpolicy.Rule{{Principal: "tag:viewer", Methods: []string{"GET"}}},
		Lessees:   []string{"tag:agent-runner"},
		MaxLeases: 150, MaxLeasesPerLessee: 60, MaxTTL: "4h", DefaultTTL: "30m"}
}

func TestValidatePoolsTable(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*GatewayConfig)
		ok     bool
	}{
		{"valid", func(*GatewayConfig) {}, true},
		{"remote single port", func(g *GatewayConfig) { g.Pools[0].Targets = []string{"remote:tag:devbox:3000"} }, true},
		{"two pools", func(g *GatewayConfig) {
			p := validPool()
			p.Name = "b"
			p.Ports = GatewayPorts{From: 9200, To: 9210}
			p.MaxLeases, p.MaxLeasesPerLessee = 5, 5
			g.Pools = append(g.Pools, p)
		}, true},
		{"overlaps gateway range", func(g *GatewayConfig) {
			g.Pools[0].Ports = GatewayPorts{From: 8490, To: 8510}
			g.Pools[0].MaxLeases = 10
			g.Pools[0].MaxLeasesPerLessee = 10
		}, false},
		{"overlaps pool", func(g *GatewayConfig) {
			p := validPool()
			p.Name = "b"
			p.Ports = GatewayPorts{From: 9199, To: 9205}
			p.MaxLeases, p.MaxLeasesPerLessee = 5, 5
			g.Pools = append(g.Pools, p)
		}, false},
		{"duplicate name", func(g *GatewayConfig) {
			p := validPool()
			p.Ports = GatewayPorts{From: 9300, To: 9399}
			g.Pools = append(g.Pools, p)
		}, false},
		{"bad port in range", func(g *GatewayConfig) {
			g.Pools[0].Ports = GatewayPorts{From: 6000, To: 6010}
			g.Pools[0].MaxLeases = 5
			g.Pools[0].MaxLeasesPerLessee = 5
		}, false},
		{"too many ports", func(g *GatewayConfig) {
			g.Pools[0].Ports = GatewayPorts{From: 20000, To: 20000 + callerpolicy.MaxPoolPorts}
		}, false},
		{"zero generation", func(g *GatewayConfig) { g.Pools[0].Generation = 0 }, false},
		{"bare remote tag", func(g *GatewayConfig) { g.Pools[0].Targets = []string{"remote:tag:devbox"} }, false},
		{"remote host", func(g *GatewayConfig) { g.Pools[0].Targets = []string{"remote:devbox.example.ts.net:3000"} }, false},
		{"leading zero port", func(g *GatewayConfig) { g.Pools[0].Targets = []string{"local:07000"} }, false},
		{"reversed range", func(g *GatewayConfig) { g.Pools[0].Targets = []string{"local:8000-7000"} }, false},
		{"no targets", func(g *GatewayConfig) { g.Pools[0].Targets = nil }, false},
		{"login lessee", func(g *GatewayConfig) { g.Pools[0].Lessees = []string{"a@example.com"} }, false},
		{"node lessee", func(g *GatewayConfig) { g.Pools[0].Lessees = []string{"node:nA"} }, false},
		{"invalid rule", func(g *GatewayConfig) { g.Pools[0].Callers[0].Methods = nil }, false},
		{"leases beyond size", func(g *GatewayConfig) { g.Pools[0].MaxLeases = 201 }, false},
		{"per lessee beyond total", func(g *GatewayConfig) { g.Pools[0].MaxLeasesPerLessee = 151 }, false},
		{"ttl beyond ceiling", func(g *GatewayConfig) { g.Pools[0].MaxTTL = "8d" }, false},
		{"default above max", func(g *GatewayConfig) { g.Pools[0].DefaultTTL = "5h" }, false},
	}
	for _, c := range cases {
		g := &GatewayConfig{Enabled: true, Ports: DefaultGatewayPorts(), Pools: []RoutePool{validPool()}}
		c.mutate(g)
		err := ValidateGatewayConfig(g)
		if (err == nil) != c.ok {
			t.Errorf("%s: ValidateGatewayConfig() = %v, want ok=%v", c.name, err, c.ok)
		}
		if err != nil && codeOf(err) != CodeInvalidPolicy {
			t.Errorf("%s: code %q", c.name, codeOf(err))
		}
	}
}

func TestRequiredCapabilities(t *testing.T) {
	gw := &PortalConfig{Gateway: &GatewayConfig{Pools: []RoutePool{validPool()}}}
	cases := []struct {
		name string
		reg  *Registry
		want []string
	}{
		{"nil", nil, nil},
		{"empty", &Registry{}, nil},
		{"rules", &Registry{Services: []Service{agentService()}}, []string{"callers"}},
		{"cleared rules keep callers", &Registry{Services: []Service{{CallerMode: callerpolicy.CallerModeRules}}}, []string{"callers"}},
		{"revision only", &Registry{Policy: &Policy{PolicyRevision: 4}}, nil},
		{"everything", &Registry{Services: []Service{agentService()}, Blocks: []Block{validBlock()}, Portal: gw, Policy: &Policy{PolicyRevision: 1, UpstreamDenyPorts: []int{9}}}, []string{"callers", "blocks", "pools", "upstream_deny"}},
	}
	for _, c := range cases {
		if got := RequiredCapabilities(c.reg); !slices.Equal(got, c.want) {
			t.Errorf("%s: RequiredCapabilities() = %v, want %v", c.name, got, c.want)
		}
		for _, name := range RequiredCapabilities(c.reg) {
			if !callerpolicy.KnownCapability(name) {
				t.Errorf("%s: unknown capability %q", c.name, name)
			}
		}
	}
}

func TestSchema4ErrorCodesAreClassified(t *testing.T) {
	for _, err := range []error{
		validateServiceCallers(Service{Type: TypeTCP, CallerMode: "rules"}),
		validateBlocks([]Block{{}}, nil),
		validatePolicy(&Policy{}),
	} {
		var coded CodedError
		if !errors.As(err, &coded) || coded.Code == "" {
			t.Errorf("error %v carries no stable code", err)
		}
	}
}
