package sessionwire

import (
	"net/http"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/affinity"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

func TestNativeHintExtractionBoundsAndAmbiguity(t *testing.T) {
	t.Run("body", func(t *testing.T) {
		for _, body := range []string{
			`{"prompt_cache_key":"a","prompt_cache_key":"b"}`,
			`{"prompt_cache_key":"a","PROMPT_CACHE_KEY":"b"}`,
			`{"prompt_cache_key":"\u0000"}`,
			`{"prompt_cache_key":123}`,
			`{"prompt_cache_key":"` + strings.Repeat("a", affinity.MaxNativeHintBytes+1) + `"}`,
			`{"metadata":{"prompt_cache_key":"a"}}`,
		} {
			if PromptCacheKeyHint(t.Context(), []byte(body)).Valid() {
				t.Fatal("ambiguous, invalid, oversized or nested prompt cache key became a hint")
			}
		}
	})
	t.Run("header", func(t *testing.T) {
		h := make(http.Header)
		h.Set("session_id", "single-token")
		if !CodexSessionHint(h, aipsdk.HTTPHeaders{}).Valid() {
			t.Fatal("a single native header was not recognized")
		}
		if CodexSessionHint(h, aipsdk.HTTPHeaders{SessionID: []string{"SESSION_ID"}}).Valid() {
			t.Fatal("the operator's authoritative header became an advisory hint")
		}
		h.Add("Session_id", "second-token")
		if CodexSessionHint(h, aipsdk.HTTPHeaders{}).Valid() {
			t.Fatal("ambiguous native headers became a hint")
		}
	})
	t.Run("claude", func(t *testing.T) {
		for _, body := range []string{
			`{"metadata":{"user_id":"ordinary-account"}}`,
			`{"metadata":{"user_id":"{\"session_id\":\"91e11a53-5520-40d4-9787-28678174af0b\"}"}}`,
			`{"metadata":{"user_id":"{\"device_id\":\"id\",\"account_uuid\":\"\",\"session_id\":\"old\",\"session_id\":\"91e11a53-5520-40d4-9787-28678174af0b\"}"}}`,
			`{"metadata":{"user_id":"user_mydevice_account_account_session_invalid"}}`,
			`{"metadata":{"user_id":"user_mydevice_account_account_session_91e11a53-5520-40d4-9787-28678174af0b","user_id":"ambiguous"}}`,
		} {
			if ClaudeSessionHint(t.Context(), []byte(body)).Valid() {
				t.Fatal("non-session metadata became a hint")
			}
		}
	})
}
