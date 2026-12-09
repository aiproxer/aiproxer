package provideranswer

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"
)

func TestFromOpenAISDKDoesNotRenderStreamPayload(t *testing.T) {
	t.Parallel()
	cause := &ssestream.StreamError{Message: "synthetic-private-provider-text"}
	err := FromOpenAISDK(cause)
	if !errors.Is(err, cause) || err.Error() != "OpenAI-compatible upstream stream failed" {
		t.Fatal("expected a content-free summary that preserves the stream error type")
	}
	if _, ok := aipapi.ProviderAnswerStatus(err); ok {
		t.Fatal("stream error is not an HTTP error response")
	}
}

func TestFromOpenAISDKCarriesOnlyProviderAnswers(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantOK     bool
	}{
		{name: "nil", err: nil},
		{name: "timeout", err: context.DeadlineExceeded},
		{name: "cancel", err: context.Canceled},
		{name: "transport", err: errors.New("dial tcp 127.0.0.1: connect: connection refused")},
		{name: "server_answer", err: fmt.Errorf("upstream: %w", &openai.Error{StatusCode: 503}), wantStatus: 503, wantOK: true},
		{name: "client_answer", err: &openai.Error{StatusCode: 429}, wantStatus: 429, wantOK: true},
		{name: "success_status", err: &openai.Error{StatusCode: 200}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FromOpenAISDK(tc.err)
			status, ok := aipapi.ProviderAnswerStatus(got)
			if ok != tc.wantOK || status != tc.wantStatus {
				t.Fatalf("ProviderAnswerStatus(%v) = %d,%t, want %d,%t", got, status, ok, tc.wantStatus, tc.wantOK)
			}
			if tc.err != nil && !errors.Is(got, tc.err) {
				t.Fatalf("wrapped error lost its cause: %v", got)
			}
		})
	}
}
