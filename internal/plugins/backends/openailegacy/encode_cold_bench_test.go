package openailegacy_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func coldEncodeCall(text string, messages int) *aipapi.Call {
	items := make([]aipapi.Item, 0, messages)
	for i := range messages {
		role := aipapi.RoleUser
		if i%2 == 1 {
			role = aipapi.RoleAssistant
		}
		items = append(items, aipapi.Item{
			Kind:    aipapi.ItemKindMessage,
			Role:    role,
			Status:  aipapi.ItemStatusCompleted,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
		})
	}
	call := &aipapi.Call{
		Instructions: []aipapi.Message{{
			Role:  aipapi.RoleSystem,
			Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: strings.Repeat("s", 8192)}},
		}},
		Items: items,
	}
	for i := range 8 {
		call.Tools = append(call.Tools, aipapi.ToolDef{
			Name:        fmt.Sprintf("tool-%d", i),
			Description: "lookup",
			Parameters:  jsoncodec.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`),
		})
	}
	if err := call.Validate(); err != nil {
		panic(err)
	}
	return call
}

func coldEncodeBody(b *testing.B, call *aipapi.Call) int64 {
	b.Helper()
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gpt-4o-mini"}}
	projected, fragments, err := backend.ProjectCall(b.Context(), *call)
	if err != nil {
		b.Fatal(err)
	}
	p, err := backend.ParamsForCall(&projected, cand)
	if err != nil {
		b.Fatal(err)
	}
	skeleton, err := p.MarshalJSON()
	if err != nil {
		b.Fatal(err)
	}
	if !fragments.Present() {
		_, _ = io.Discard.Write(skeleton)
		return int64(len(skeleton))
	}
	body, err := fragments.Measure().Prepare(b.Context(), skeleton)
	if err != nil {
		b.Fatal(err)
	}
	defer body.Close()
	req := httptest.NewRequestWithContext(b.Context(), http.MethodPost, "http://backend.invalid/v1/chat/completions", strings.NewReader(""))
	resp, err := body.Send(req, func(r *http.Request) (*http.Response, error) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	if err != nil {
		b.Fatal(err)
	}
	_ = resp.Body.Close()
	return body.Len()
}

// BenchmarkEncodeColdCall measures the Legacy Chat backend encode of a
// typical agent-shaped call (many small text parts) through the same
// ProjectCall + SDK marshal + fragment send the plugin performs.
func BenchmarkEncodeColdCall(b *testing.B) {
	plain := strings.Repeat("x", 3072)
	jsonish := strings.Repeat(`{"tool":"lookup","result":"ok","n":42}`+"\n", 80)
	for _, tc := range []struct {
		name     string
		text     string
		messages int
	}{
		{"plain", plain, 172},
		{"jsonish", jsonish, 172},
		{"jsonish16k", strings.Repeat(`{"tool":"lookup","result":"ok","n":42}`+"\n", 400), 32},
	} {
		call := coldEncodeCall(tc.text, tc.messages)
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(coldEncodeBody(b, call))
			for b.Loop() {
				_ = coldEncodeBody(b, call)
			}
		})
	}
}
