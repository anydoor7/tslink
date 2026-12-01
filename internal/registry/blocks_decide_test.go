package registry

import (
	"testing"
	"time"

	"github.com/anydoor7/tslink/internal/callerpolicy"
)

func TestDecideBlocks(t *testing.T) {
	now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	cases := []struct {
		name   string
		blocks []Block
		app    string
		caller *callerpolicy.Caller
		public bool
		want   string
		needID bool
	}{
		{
			name:   "freeze",
			blocks: []Block{{ID: "b1", Kind: BlockKindFreeze, Scope: BlockScope{Apps: []string{"web"}}, Reason: "pause", By: "o", Revision: 1, CreatedAt: now}},
			app:    "web", caller: &callerpolicy.Caller{Tags: []string{"tag:agent"}}, want: callerpolicy.ReasonFrozen,
		},
		{
			name:   "isolate match",
			blocks: []Block{{ID: "b2", Kind: BlockKindIsolate, Principal: "tag:agent", Scope: BlockScope{Apps: []string{"web"}}, Reason: "runaway", By: "o", Revision: 1, CreatedAt: now}},
			app:    "web", caller: &callerpolicy.Caller{Tags: []string{"tag:agent"}}, want: callerpolicy.ReasonIsolated,
		},
		{
			name:   "isolate miss",
			blocks: []Block{{ID: "b2", Kind: BlockKindIsolate, Principal: "tag:agent", Scope: BlockScope{Apps: []string{"web"}}, Reason: "runaway", By: "o", Revision: 1, CreatedAt: now}},
			app:    "web", caller: &callerpolicy.Caller{Tags: []string{"tag:other"}},
		},
		{
			name:   "unknown identity for isolate",
			blocks: []Block{{ID: "b2", Kind: BlockKindIsolate, Principal: "tag:agent", Scope: BlockScope{Apps: []string{"web"}}, Reason: "runaway", By: "o", Revision: 1, CreatedAt: now}},
			app:    "web", needID: true,
		},
		{
			name: "funnel visitor frozen not isolated",
			blocks: []Block{
				{ID: "b2", Kind: BlockKindIsolate, Principal: "tag:agent", Scope: BlockScope{Apps: []string{"web"}}, Reason: "runaway", By: "o", Revision: 1, CreatedAt: now},
				{ID: "b1", Kind: BlockKindFreeze, Scope: BlockScope{Apps: []string{"web"}}, Reason: "pause", By: "o", Revision: 1, CreatedAt: now},
			},
			app: "web", public: true, caller: &callerpolicy.Caller{Tags: []string{"tag:agent"}}, want: callerpolicy.ReasonFrozen,
		},
		{
			name:   "expired block skipped",
			blocks: []Block{{ID: "b3", Kind: BlockKindFreeze, Scope: BlockScope{Apps: []string{"api"}}, Reason: "old", By: "o", Revision: 1, CreatedAt: now, ExpiresAt: &past}},
			app:    "api", caller: &callerpolicy.Caller{Tags: []string{"tag:agent"}},
		},
		{
			name:   "not yet expired",
			blocks: []Block{{ID: "b4", Kind: BlockKindFreeze, Scope: BlockScope{Apps: []string{"api"}}, Reason: "later", By: "o", Revision: 1, CreatedAt: now, ExpiresAt: &future}},
			app:    "api", caller: &callerpolicy.Caller{Tags: []string{"tag:agent"}}, want: callerpolicy.ReasonFrozen,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := DecideBlocks(c.blocks, c.app, c.caller, c.public, now)
			if d.Reason != c.want || d.NeedIdentity != c.needID {
				t.Fatalf("DecideBlocks() = %+v, want reason=%q needIdentity=%v", d, c.want, c.needID)
			}
		})
	}
}
