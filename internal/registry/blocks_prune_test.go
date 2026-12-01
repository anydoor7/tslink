package registry

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// Expired blocks enforce nothing and are dropped by the next block write, so
// short-lived blocks can never fill the table against other apps' stops.
func TestAddBlockDropsExpiredBlocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	if _, err := Add(path, Service{Name: "web", Type: TypeProxy, Target: "http://127.0.0.1:3000"}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2030, 5, 1, 0, 0, 0, 0, time.UTC)
	expires := t0.Add(time.Hour)
	short, err := AddBlock(context.Background(), path, BlockRequest{Kind: BlockKindFreeze, Scope: BlockScope{Apps: []string{"web"}}, Reason: "short", By: "o", ExpiresAt: &expires, Now: t0})
	if err != nil {
		t.Fatal(err)
	}
	kept, err := AddBlock(context.Background(), path, BlockRequest{Kind: BlockKindFreeze, Scope: BlockScope{Apps: []string{"web"}}, Reason: "open", By: "o", Now: t0.Add(30 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	later, err := AddBlock(context.Background(), path, BlockRequest{Kind: BlockKindFreeze, Scope: BlockScope{Apps: []string{"web"}}, Reason: "later", By: "o", Now: t0.Add(2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	reg, _, err := LoadForRuntime(path)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, b := range reg.Blocks {
		ids = append(ids, b.ID)
	}
	if len(ids) != 2 || ids[0] != kept.Block.ID || ids[1] != later.Block.ID {
		t.Fatalf("blocks %v, want the expired %s dropped and %s, %s kept", ids, short.Block.ID, kept.Block.ID, later.Block.ID)
	}
}
