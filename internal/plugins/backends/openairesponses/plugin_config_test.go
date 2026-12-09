package openairesponses

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestNew_rejectsEmptyBaseURL(t *testing.T) {
	t.Parallel()
	be := New(Config{BaseURL: "", APIKey: "k"})
	_, err := be.Open(context.Background(), aipapi.Call{}, routing.AttemptCandidate{})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "base_url") {
		t.Fatalf("unexpected err: %v", err)
	}
}

func TestNew_rejectsWhitespaceOnlyBaseURL(t *testing.T) {
	t.Parallel()
	be := New(Config{BaseURL: " \t", APIKey: "k"})
	_, err := be.Open(context.Background(), aipapi.Call{}, routing.AttemptCandidate{})
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestNew_NativePlanningRequiresOfficialOrigin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		baseURL string
		want    string
	}{
		{"https://api.openai.com/v1", "openai"},
		{"https://api.openai.com/v1/", "openai"},
		{"http://api.openai.com/v1", ""},
		{"https://api.openai.com/v1/other", ""},
		{"https://api.openai.com.example.invalid/v1", ""},
		{"https://example.com/v1", ""},
		{"", ""},
	} {
		be := New(Config{BaseURL: tc.baseURL, APIKey: "synthetic-test-key"})
		wantEndpoint := ""
		if tc.want != "" {
			wantEndpoint = "/v1/responses"
		}
		if be.NativePlanProtocol != tc.want || be.NativePlanEndpoint != wantEndpoint {
			t.Errorf("base URL %q: native protocol/endpoint = %q/%q, want %q/%q",
				tc.baseURL, be.NativePlanProtocol, be.NativePlanEndpoint, tc.want, wantEndpoint)
		}
	}
}

func TestNew_Open_nilContext(t *testing.T) {
	t.Parallel()
	be := New(Config{BaseURL: "https://example.com/v1", APIKey: "k"})
	_, err := be.Open(nil, aipapi.Call{}, routing.AttemptCandidate{})
	if !errors.Is(err, aipapi.ErrNilContext) {
		t.Fatalf("expected ErrNilContext, got %v", err)
	}
}
