package openailegacy_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/tidwall/sjson"
)

func egressTextCall(nMsgs, textLen int, escaped bool) aipapi.Call {
	pattern := "lorem ipsum dolor sit amet consectetur adipiscing elit sed do eiusmod tempor "
	if escaped {
		pattern = "func f() { return \"<hello>&world\" }\nlog [INFO] entry=\"ok\" 200 0.123s\n"
	}
	text := strings.Repeat(pattern, textLen/len(pattern)+1)[:textLen]
	items := make([]aipapi.Item, nMsgs)
	for i := range items {
		role := aipapi.RoleUser
		if i%2 == 1 {
			role = aipapi.RoleAssistant
		}
		items[i] = aipapi.Item{
			Kind:    aipapi.ItemKindMessage,
			Role:    role,
			Status:  aipapi.ItemStatusCompleted,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
		}
	}
	return aipapi.Call{Items: items}
}

var egressSink int64

func benchEgressChain(b *testing.B, call aipapi.Call) {
	b.Helper()
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "capacity-model"}}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		projected, fragments, err := openailegacy.ProjectCall(ctx, call)
		if err != nil {
			b.Fatal(err)
		}
		p, err := openailegacy.ParamsForCall(&projected, cand)
		if err != nil {
			b.Fatal(err)
		}
		body, err := p.MarshalJSON()
		if err != nil {
			b.Fatal(err)
		}
		// Mirror openai-go NewStreaming: appends WithJSONSet("stream", true).
		body, err = sjson.SetBytes(body, "stream", true)
		if err != nil {
			b.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://upstream.invalid/v1/chat/completions", bytes.NewReader(body))
		if err != nil {
			b.Fatal(err)
		}
		req.ContentLength = int64(len(body))
		resp, err := fragments.Middleware(req, func(req *http.Request) (*http.Response, error) {
			n, err := io.Copy(io.Discard, req.Body)
			egressSink += n
			_ = req.Body.Close()
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, err
		})
		if err != nil {
			b.Fatal(err)
		}
		_ = resp.Body.Close()
	}
}

// BenchmarkEgressTypicalChain measures the full Chat egress encode chain
// (streamjson project + SDK params marshal + SDK stream sjson + fragment
// middleware) at harness shapes.
func BenchmarkEgressTypicalChain(b *testing.B) {
	b.Run("typical/plain", func(b *testing.B) {
		benchEgressChain(b, egressTextCall(172, 3300, false))
	})
	b.Run("typical/escaped", func(b *testing.B) {
		benchEgressChain(b, egressTextCall(172, 3300, true))
	})
	b.Run("max/plain", func(b *testing.B) {
		benchEgressChain(b, egressTextCall(1200, 3500, false))
	})
	b.Run("bigparts/escaped", func(b *testing.B) {
		benchEgressChain(b, egressTextCall(8, 256<<10, true))
	})
}
