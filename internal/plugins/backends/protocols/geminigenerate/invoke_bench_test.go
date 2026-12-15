package geminigenerate

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func BenchmarkBuildContents(b *testing.B) {
	messages := make([]aipapi.Message, 1000)
	for i := range 1000 {
		messages[i] = aipapi.Message{
			Role: aipapi.RoleUser,
			Parts: []aipapi.Part{
				aipapi.TextPart("hello world"),
			},
		}
	}

	b.ReportAllocs()
	for b.Loop() {
		_, _ = buildContents(messages)
	}
}

func BenchmarkUserPartsToGenaiParts(b *testing.B) {
	parts := make([]aipapi.Part, 1000)
	for i := range 1000 {
		parts[i] = aipapi.TextPart("hello world")
	}

	b.ReportAllocs()
	for b.Loop() {
		_, _ = userPartsToGenaiParts(parts, nil)
	}
}

func BenchmarkAssistantPartsToGenaiParts(b *testing.B) {
	parts := make([]aipapi.Part, 1000)
	for i := range 1000 {
		parts[i] = aipapi.TextPart("hello world")
	}

	b.ReportAllocs()
	for b.Loop() {
		_, _ = assistantPartsToGenaiParts(parts, nil)
	}
}

func BenchmarkSpilledRequestBody(b *testing.B) {
	const payloadBytes = 5 << 20
	payload := strings.Repeat("x", payloadBytes)
	blob := newBenchmarkBlob(b, payload)
	base := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: payload}}}}}
	spilled := aipapi.CloneCall(base)
	spilled.Items[0].Content[0].Text, spilled.Items[0].Content[0].TextBlob = "", blob
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.5-flash"}}

	for _, tc := range []struct {
		name string
		call aipapi.Call
	}{
		{name: "inline", call: base},
		{name: "spilled", call: spilled},
	} {
		b.Run(tc.name, func(b *testing.B) {
			be := NewBackend(Config{
				BaseURL:    "https://example.test",
				APIKey:     "test-key",
				HTTPClient: &http.Client{Transport: requestBodyCheck{minBytes: payloadBytes}},
			})
			b.ReportAllocs()
			b.SetBytes(payloadBytes)
			for b.Loop() {
				stream, err := be.Open(b.Context(), tc.call, cand)
				if err != nil {
					b.Fatal(err)
				}
				if err := stream.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// requestBodyCheck proves the benchmark timed a real serialized provider body.
type requestBodyCheck struct{ minBytes int64 }

func (c requestBodyCheck) RoundTrip(req *http.Request) (*http.Response, error) {
	n, err := io.Copy(io.Discard, req.Body)
	closeErr := req.Body.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	if n < c.minBytes || req.ContentLength != n {
		return nil, fmt.Errorf("gemini benchmark body: read %d bytes at Content-Length %d, want at least %d", n, req.ContentLength, c.minBytes)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(credentialRotationSuccessSSE)),
		Request:    req,
	}, nil
}

type benchmarkBlobSource struct {
	data string
	sum  [32]byte
}

func (s *benchmarkBlobSource) Len() int64       { return int64(len(s.data)) }
func (s *benchmarkBlobSource) SHA256() [32]byte { return s.sum }
func (s *benchmarkBlobSource) Open() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(s.data)), nil
}

func newBenchmarkBlob(b *testing.B, data string) *aipapi.ContentBlob {
	b.Helper()
	blob, err := aipapi.NewContentBlob(&benchmarkBlobSource{data: data, sum: sha256.Sum256([]byte(data))})
	if err != nil {
		b.Fatal(err)
	}
	return blob
}

func BenchmarkBuildTools(b *testing.B) {
	tools := make([]aipapi.ToolDef, 1000)
	for i := range 1000 {
		tools[i] = aipapi.ToolDef{
			Name:        "test",
			Description: "desc",
			Parameters:  json.RawMessage(`{"type": "object"}`),
		}
	}

	b.ReportAllocs()
	for b.Loop() {
		_, _ = buildTools(tools)
	}
}
