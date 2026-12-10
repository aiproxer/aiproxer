package openairesponses

import (
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

func BenchmarkContinuationFinish(b *testing.B) {
	for _, size := range []struct {
		name string
		n    int
	}{{"64KiB", 64 << 10}, {"1MiB", 1 << 20}, {"4MiB", 4 << 20}} {
		b.Run(size.name, func(b *testing.B) {
			const partSize = 8192
			const sentence = "the quick brown fox jumps over the lazy dog. "
			text := strings.Repeat(sentence, partSize/len(sentence)+1)[:partSize]
			items := make([]aipapi.Item, size.n/partSize)
			for i := range items {
				items[i] = aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}
			}
			ctx := b.Context()
			store := aipcont.NewMemoryStore()
			b.Cleanup(func() {
				if err := store.Close(); err != nil {
					b.Error(err)
				}
			})
			owner := aipcont.Scope{TenantID: "tenant", PrincipalID: "principal"}
			policy := aipcont.StoragePolicy{Mode: aipcont.PersistencePersistent, TTL: 24 * time.Hour, AllowIncomplete: true, Limits: aipcont.DefaultStorageLimits()}
			out := []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Acknowledged."}}}}
			b.ReportAllocs()
			for b.Loop() {
				id, err := store.Reserve(ctx, owner, policy)
				if err != nil {
					b.Fatal(err)
				}
				turn := continuationTurn{store: store, record: aipcont.ContinuationRecord{ID: id, Scope: owner, ProfileID: ProfileID, Lineage: aipcont.Lineage{ProfileID: ProfileID}, Policy: policy, ChainDepth: 1, InputItems: items}}
				if err := turn.finish(ctx, EncodeOptions{}, out, "completed"); err != nil {
					b.Fatal(err)
				}
				if !turn.saved {
					b.Fatal("turn not saved")
				}
				if err := store.Delete(ctx, owner, id); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
