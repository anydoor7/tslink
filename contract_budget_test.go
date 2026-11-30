package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Byte budgets from AGENTS.md: the root entry stays within 8 KiB, and each
// CONTRACT*.md and the runbook within 4 KiB, so an agent can load any of them
// whole. A contract that outgrows its budget moves detail elsewhere instead.
const (
	agentsBudget   = 8 << 10
	contractBudget = 4 << 10
)

func TestContractByteBudgets(t *testing.T) {
	check := func(path string, budget int) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			return
		}
		if info.Size() > int64(budget) {
			t.Errorf("%s is %d bytes, over its %d-byte budget", path, info.Size(), budget)
		}
	}
	check("AGENTS.md", agentsBudget)
	check(filepath.Join("docs", "RUNBOOK.md"), contractBudget)
	var contracts []string
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "dist", "third_party", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), "CONTRACT") && strings.HasSuffix(d.Name(), ".md") {
			contracts = append(contracts, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(contracts) < 7 {
		t.Fatalf("found %d contracts (%v); the walk is not seeing the tree", len(contracts), contracts)
	}
	for _, path := range contracts {
		check(path, contractBudget)
	}
}

// The clock seam section moved out of the server contract verbatim; the
// server contract keeps a normative pointer so the rule is still one hop away.
func TestServerContractPointsAtClockSeamContract(t *testing.T) {
	server, err := os.ReadFile(filepath.Join("internal", "server", "CONTRACT.md"))
	if err != nil {
		t.Fatal(err)
	}
	clock, err := os.ReadFile(filepath.Join("internal", "server", "CONTRACT-clock.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(server), "Normative: [CONTRACT-clock.md](CONTRACT-clock.md)") {
		t.Fatal("internal/server/CONTRACT.md lost its normative pointer to CONTRACT-clock.md")
	}
	for _, rule := range []string{"**Capture rule**", "**Far-from-wall-time rule**", "**Sync reads**", "**Pinned behaviour**"} {
		if !strings.Contains(string(clock), rule) {
			t.Errorf("CONTRACT-clock.md lost %s", rule)
		}
		if strings.Contains(string(server), rule) {
			t.Errorf("internal/server/CONTRACT.md still carries %s; it lives in CONTRACT-clock.md", rule)
		}
	}
}
