package openailegacy

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func FuzzHandleChatCompletionChunk(f *testing.F) {
	f.Add([]byte(`{"choices":[{"index":0,"delta":{"content":"x"}}]}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		raw = testkit.CapBytes(raw, 256<<10)
		var ch leanChatChunk
		if err := jsoncodec.Unmarshal(raw, &ch); err != nil {
			return
		}
		s := &chatStream{}
		_ = s.handleChunk(ch)
	})
}
