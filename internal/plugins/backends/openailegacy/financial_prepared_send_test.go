package openailegacy_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	chatfrontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	refbackend "github.com/aiproxer/aiproxer/internal/refbackend/openaichat"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

type bf403Control struct {
	mu           sync.Mutex
	prepares     int
	inputs       []billing.PreparedSendInput
	dispositions []billing.PreparedSendDisposition
	events       []string
	deny         error
	ackErr       error
	committed    bool
}

func (c *bf403Control) PrepareSend(_ context.Context, in billing.PreparedSendInput) (billing.PreparedSendReceipt, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prepares++
	c.inputs = append(c.inputs, in)
	c.events = append(c.events, fmt.Sprintf("prepare:%d", c.prepares))
	if c.deny != nil {
		return billing.PreparedSendReceipt{}, c.deny
	}
	return billing.PreparedSendReceipt{
		StoreID:       "store-bf403",
		AccountID:     "account-bf403",
		CallID:        "call-bf403",
		BLegID:        "bleg-bf403",
		SendOrdinal:   int64(c.prepares),
		RequestDigest: in.RequestDigest,
		Token:         "token-bf403",
	}, nil
}

func (c *bf403Control) RecordSendDisposition(_ context.Context, _ billing.PreparedSendReceipt, disposition billing.PreparedSendDisposition) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dispositions = append(c.dispositions, disposition)
	c.events = append(c.events, "disposition:"+string(disposition.State))
	c.committed = true
	return c.ackErr
}

func (c *bf403Control) snapshot() (prepares int, inputs []billing.PreparedSendInput, dispositions []billing.PreparedSendDisposition, committed bool, events []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.prepares, append([]billing.PreparedSendInput(nil), c.inputs...), append([]billing.PreparedSendDisposition(nil), c.dispositions...), c.committed, append([]string(nil), c.events...)
}

func bf403Profile() *backend.FinancialProfile {
	return &backend.FinancialProfile{
		ID:                      backend.FinancialProfileOpenAIChatTextFS1,
		InputCeilingSource:      backend.FinancialInputCeilingProviderContext,
		InputCeilingTokens:      4096,
		CatalogOutputTokens:     8000,
		OutputIncludesReasoning: true,
		OutputCapEnforced:       true,
	}
}

func bf403NonReasoningProfile() *backend.FinancialProfile {
	profile := bf403Profile()
	profile.OutputIncludesReasoning = false
	return profile
}

func bf403Call(streaming bool) aipapi.Call {
	call := aipapi.Call{
		ID:    "bf403-call",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "authorize the final payload"}}}},
	}
	if !streaming {
		call.Invocation.TransportMode = aipapi.TransportModeNonStreaming
	}
	return call
}

func bf403Candidate() routing.AttemptCandidate {
	return routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: "gpt-4o-mini"}}
}

func bf403Bearer(r *http.Request) string {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(header, "Bearer ") {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
}

func bf403NewBackend(srv *httptest.Server, profile *backend.FinancialProfile, sdkMaxRetries *int) execbackend.Backend {
	return backend.New(backend.Config{
		BaseURL:          srv.URL + "/v1",
		APIKey:           "sk-test",
		HTTPClient:       srv.Client(),
		SDKMaxRetries:    sdkMaxRetries,
		FinancialProfile: profile,
	})
}

func bf403DecodeBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	return decoded
}

func bf403RequireFacts(t *testing.T, inputs []billing.PreparedSendInput, wantProviderRef string) {
	t.Helper()
	if len(inputs) != 1 {
		t.Fatalf("prepared-send inputs = %d, want 1", len(inputs))
	}
	input := inputs[0]
	if input.Backend != backend.ID || input.Model != "gpt-4o-mini" {
		t.Fatalf("backend/model facts = %q/%q", input.Backend, input.Model)
	}
	if input.EconomicProfileID != backend.FinancialProfileOpenAIChatTextFS1 {
		t.Fatalf("economic profile = %q", input.EconomicProfileID)
	}
	if !input.InputCeiling.Present || input.InputCeiling.Tokens != 4096 {
		t.Fatalf("input ceiling = %#v, want present 4096", input.InputCeiling)
	}
	if !input.CatalogOutputCeiling.Present || input.CatalogOutputCeiling.Tokens != 8000 {
		t.Fatalf("catalog output ceiling = %#v, want present 8000", input.CatalogOutputCeiling)
	}
	if !input.TransmittedOutputCap.Present || input.TransmittedOutputCap.Tokens != 64 {
		t.Fatalf("transmitted output cap = %#v, want present 64", input.TransmittedOutputCap)
	}
	if !input.OutputCapEnforced || input.Multiplicity != 1 {
		t.Fatalf("enforced=%v multiplicity=%d", input.OutputCapEnforced, input.Multiplicity)
	}
	if input.ProviderAccountRef != wantProviderRef {
		t.Fatalf("provider account ref = %q, want %q", input.ProviderAccountRef, wantProviderRef)
	}
	if len(input.RequestDigest) != 64 {
		t.Fatalf("request digest = %q, want 64 lowercase hex", input.RequestDigest)
	}
	for _, r := range input.RequestDigest {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			t.Fatalf("request digest = %q, want lowercase hex", input.RequestDigest)
		}
	}
}

type spilledText string

func (s spilledText) Len() int64       { return int64(len(s)) }
func (s spilledText) SHA256() [32]byte { return sha256.Sum256([]byte(s)) }
func (s spilledText) Open() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(string(s))), nil
}

func TestSpilledChatPreservesWire(t *testing.T) {
	var captured atomic.Value
	srv := httptest.NewServer(refbackend.NewHandler(refbackend.Config{OnRequestBody: func(raw []byte) {
		captured.Store(string(raw))
	}}))
	t.Cleanup(srv.Close)
	be := bf403NewBackend(srv, bf403Profile(), nil)
	text := strings.Repeat("α <>& ", 12000) + "\u2028\n\"\\"
	padded := "\u2003\t " + text + " \u2028\n"
	blob, err := aipapi.NewContentBlob(spilledText(padded))
	if err != nil {
		t.Fatal(err)
	}
	call := bf403Call(true)
	send := func(p aipapi.Part) string {
		call.Instructions = []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{p, aipapi.TextPart(" \t keep interior \u2003")}}}
		control := &bf403Control{}
		ctx := billing.WithPreparedSendControl(t.Context(), control)
		stream, err := be.Open(ctx, call, bf403Candidate())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := aipapi.Collect(t.Context(), stream); err != nil {
			t.Fatal(err)
		}
		wire, ok := captured.Load().(string)
		if !ok {
			t.Fatal("request body was not captured")
		}
		prepares, inputs, _, _, _ := control.snapshot()
		if prepares != 1 || inputs[0].RequestDigest != fmt.Sprintf("%x", sha256.Sum256([]byte(wire))) {
			t.Fatal("FS1 did not prepare the exact transmitted bytes")
		}
		return wire
	}
	want := send(aipapi.TextPart(padded))
	got := send(aipapi.Part{Kind: aipapi.PartText, TextBlob: blob})
	if got != want {
		t.Fatalf("spilled JSON does not match inline (sizes %d vs %d)", len(got), len(want))
	}
	var payload struct {
		Messages []struct {
			Role, Content string
		}
	}
	if err := json.Unmarshal([]byte(got), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Messages) == 0 || payload.Messages[0].Role != "system" || payload.Messages[0].Content != text+" \u2028\n\n\n \t keep interior" {
		t.Fatal("system field did not preserve the joined instruction golden")
	}
}

func TestFinancialSafetyBF403(t *testing.T) {
	t.Run("stream", func(t *testing.T) {
		var body atomic.Value
		var requests atomic.Int32
		handler := refbackend.NewHandler(refbackend.Config{OnRequestBody: func(raw []byte) {
			body.Store(append([]byte(nil), raw...))
		}})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			handler.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)

		control := &bf403Control{}
		be := bf403NewBackend(srv, bf403Profile(), nil)
		if be.PreparedSendAccountingVersion != execbackend.PreparedSendAccountingVersionV1 {
			t.Fatalf("prepared-send accounting version = %d, want %d", be.PreparedSendAccountingVersion, execbackend.PreparedSendAccountingVersionV1)
		}
		call := bf403Call(true)
		capTokens := 64
		call.Options.MaxOutputTokens = &capTokens
		ctx := billing.WithPreparedSendControl(context.Background(), control)
		stream, err := be.Open(ctx, call, bf403Candidate())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		collected, err := aipapi.Collect(context.Background(), stream)
		if err != nil {
			t.Fatalf("Collect: %v", err)
		}
		if requests.Load() != 1 {
			t.Fatalf("upstream HTTP requests = %d, want 1", requests.Load())
		}
		prepares, inputs, _, _, _ := control.snapshot()
		if prepares != 1 {
			t.Fatalf("prepared-send callback calls = %d, want 1", prepares)
		}
		bf403RequireFacts(t, inputs, "c0")
		if collected.InputTokens != 3 || collected.OutputTokens != 7 {
			t.Fatalf("authoritative token evidence in=%d out=%d, want 3/7", collected.InputTokens, collected.OutputTokens)
		}
		raw, ok := body.Load().([]byte)
		if !ok {
			t.Fatal("request body was not captured")
		}
		if want := fmt.Sprintf("%x", sha256.Sum256(raw)); inputs[0].RequestDigest != want {
			t.Fatalf("prepared digest = %s, physical JSON digest = %s", inputs[0].RequestDigest, want)
		}
		decoded := bf403DecodeBody(t, raw)
		if decoded["stream"] != true {
			t.Fatalf("stream flag = %#v, want true", decoded["stream"])
		}
		options, _ := decoded["stream_options"].(map[string]any)
		if options["include_usage"] != true {
			t.Fatalf("stream_options.include_usage = %#v, want true", options["include_usage"])
		}
		if decoded["max_completion_tokens"] != float64(64) {
			t.Fatalf("max_completion_tokens = %#v, want 64; body=%s", decoded["max_completion_tokens"], raw)
		}
		if _, present := decoded["max_tokens"]; present {
			t.Fatalf("reasoning-inclusive profile must not serialize max_tokens; body=%s", raw)
		}
	})

	t.Run("json", func(t *testing.T) {
		var body atomic.Value
		var requests atomic.Int32
		handler := refbackend.NewHandler(refbackend.Config{
			OnRequestBody: func(raw []byte) { body.Store(append([]byte(nil), raw...)) },
			NonStreamJSON: `{"id":"chatcmpl-bf403","object":"chat.completion","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":7,"total_tokens":10}}`,
		})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			handler.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)

		control := &bf403Control{}
		be := bf403NewBackend(srv, bf403Profile(), nil)
		call := bf403Call(false)
		capTokens := 64
		call.Options.MaxOutputTokens = &capTokens
		ctx := billing.WithPreparedSendControl(context.Background(), control)
		stream, err := be.Open(ctx, call, bf403Candidate())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		collected, err := aipapi.Collect(context.Background(), stream)
		if err != nil {
			t.Fatalf("Collect: %v", err)
		}
		if requests.Load() != 1 {
			t.Fatalf("upstream HTTP requests = %d, want 1", requests.Load())
		}
		prepares, inputs, _, _, _ := control.snapshot()
		if prepares != 1 {
			t.Fatalf("prepared-send callback calls = %d, want 1", prepares)
		}
		bf403RequireFacts(t, inputs, "c0")
		if collected.InputTokens != 3 || collected.OutputTokens != 7 {
			t.Fatalf("authoritative token evidence in=%d out=%d, want 3/7", collected.InputTokens, collected.OutputTokens)
		}
		raw, ok := body.Load().([]byte)
		if !ok {
			t.Fatal("request body was not captured")
		}
		decoded := bf403DecodeBody(t, raw)
		if decoded["max_completion_tokens"] != float64(64) {
			t.Fatalf("max_completion_tokens = %#v, want 64; body=%s", decoded["max_completion_tokens"], raw)
		}
	})

	t.Run("deny", func(t *testing.T) {
		t.Run("callback_denied", func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			control := &bf403Control{deny: errors.New("funding denied before send")}
			be := bf403NewBackend(srv, bf403Profile(), nil)
			ctx := billing.WithPreparedSendControl(context.Background(), control)
			if _, err := be.Open(ctx, bf403Call(true), bf403Candidate()); err == nil {
				t.Fatal("expected a prepared-send refusal")
			}
			if requests.Load() != 0 {
				t.Fatalf("upstream HTTP requests = %d, want 0 after callback denial", requests.Load())
			}
			prepares, _, _, _, _ := control.snapshot()
			if prepares != 1 {
				t.Fatalf("prepared-send callback calls = %d, want 1", prepares)
			}
		})

		t.Run("unknown_bound", func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			profile := bf403Profile()
			profile.InputCeilingTokens = 0
			be := bf403NewBackend(srv, profile, nil)
			if be.PreparedSendAccountingVersion != 0 {
				t.Fatalf("an invalid profile must not publish prepared-send accounting, got version %d", be.PreparedSendAccountingVersion)
			}
			if _, err := be.Open(context.Background(), bf403Call(true), bf403Candidate()); err == nil {
				t.Fatal("expected the invalid profile to refuse before send")
			}
			if requests.Load() != 0 {
				t.Fatalf("upstream HTTP requests = %d, want 0 for an unknown bound", requests.Load())
			}
		})
	})

	t.Run("missing_owner", func(t *testing.T) {
		for _, streaming := range []bool{true, false} {
			name := "stream"
			if !streaming {
				name = "json"
			}
			t.Run(name, func(t *testing.T) {
				var requests atomic.Int32
				var firstCredentialRequests atomic.Int32
				var secondCredential atomic.Bool
				ok := refbackend.NewHandler(refbackend.Config{
					NonStreamJSON: `{"id":"chatcmpl-bf403","object":"chat.completion","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":7,"total_tokens":10}}`,
				})
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					if bf403Bearer(r) == "sk-ok" {
						secondCredential.Store(true)
						ok.ServeHTTP(w, r)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					if firstCredentialRequests.Add(1) <= 2 {
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = w.Write([]byte(`{"error":{"message":"transient","type":"server_error"}}`))
						return
					}
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"error":{"message":"invalid api key","type":"invalid_request_error","code":"invalid_api_key"}}`))
				}))
				t.Cleanup(srv.Close)

				// The control is deliberately not attached: a profile-configured
				// adapter must refuse rather than send unaccounted inference.
				unattached := &bf403Control{}
				be := backend.New(backend.Config{
					BaseURL: srv.URL + "/v1", APIKey: "sk-bad", APIKeys: []string{"sk-bad", "sk-ok"},
					HTTPClient: srv.Client(), SDKMaxRetries: new(2), FinancialProfile: bf403Profile(),
				})
				_, err := be.Open(context.Background(), bf403Call(streaming), bf403Candidate())
				if requests.Load() != 0 {
					t.Fatalf("upstream HTTP requests = %d (first credential %d, second credential %t), want 0 without a prepared-send owner",
						requests.Load(), firstCredentialRequests.Load(), secondCredential.Load())
				}
				if secondCredential.Load() {
					t.Fatal("the second credential must not be attempted without a prepared-send owner")
				}
				if err == nil {
					t.Fatal("expected ErrPreparedSendRefused when no prepared-send owner is attached")
				}
				if !errors.Is(err, billing.ErrPreparedSendRefused) {
					t.Fatalf("error = %v, want ErrPreparedSendRefused", err)
				}
				prepares, _, dispositions, _, _ := unattached.snapshot()
				if prepares != 0 || len(dispositions) != 0 {
					t.Fatalf("unattached owner saw prepares=%d dispositions=%#v, want none", prepares, dispositions)
				}
			})
		}
	})

	t.Run("retry", func(t *testing.T) {
		t.Run("server_error_no_sdk_retry", func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"message":"boom","type":"server_error"}}`))
			}))
			t.Cleanup(srv.Close)

			control := &bf403Control{}
			be := bf403NewBackend(srv, bf403Profile(), new(2))
			ctx := billing.WithPreparedSendControl(context.Background(), control)
			if _, err := be.Open(ctx, bf403Call(true), bf403Candidate()); err == nil {
				t.Fatal("expected a 500 error")
			}
			if requests.Load() != 1 {
				t.Fatalf("upstream HTTP requests = %d, want 1 (FS1 forces zero SDK retries)", requests.Load())
			}
			prepares, _, dispositions, _, _ := control.snapshot()
			if prepares != 1 {
				t.Fatalf("prepared-send callback calls = %d, want 1", prepares)
			}
			if len(dispositions) != 0 {
				t.Fatalf("a 5xx must not record an unpaid disposition: %#v", dispositions)
			}
		})

		t.Run("lost_response_no_sdk_retry", func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				hijacker, ok := w.(http.Hijacker)
				if !ok {
					t.Error("test server does not support hijacking")
					return
				}
				conn, _, err := hijacker.Hijack()
				if err != nil {
					t.Errorf("hijack: %v", err)
					return
				}
				_ = conn.Close()
			}))
			t.Cleanup(srv.Close)

			control := &bf403Control{}
			be := bf403NewBackend(srv, bf403Profile(), new(2))
			ctx := billing.WithPreparedSendControl(context.Background(), control)
			if _, err := be.Open(ctx, bf403Call(true), bf403Candidate()); err == nil {
				t.Fatal("expected the lost response to surface as an error")
			}
			if requests.Load() != 1 {
				t.Fatalf("upstream HTTP requests = %d, want 1 (a lost response is not a retry permission)", requests.Load())
			}
			prepares, _, dispositions, _, _ := control.snapshot()
			if prepares != 1 {
				t.Fatalf("prepared-send callback calls = %d, want 1", prepares)
			}
			if len(dispositions) != 0 {
				t.Fatalf("a lost response must not record an unpaid disposition: %#v", dispositions)
			}
		})

		t.Run("auth_invalid_rotates_after_receipt", func(t *testing.T) {
			var requests atomic.Int32
			ok := refbackend.NewHandler(refbackend.Config{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if bf403Bearer(r) == "sk-bad" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"error":{"message":"invalid api key","type":"invalid_request_error","code":"invalid_api_key"}}`))
					return
				}
				ok.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)

			control := &bf403Control{}
			be := backend.New(backend.Config{
				BaseURL: srv.URL + "/v1", APIKey: "sk-bad", APIKeys: []string{"sk-bad", "sk-ok"},
				HTTPClient: srv.Client(), SDKMaxRetries: new(2), FinancialProfile: bf403Profile(),
			})
			ctx := billing.WithPreparedSendControl(context.Background(), control)
			stream, err := be.Open(ctx, bf403Call(true), bf403Candidate())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if _, err := aipapi.Collect(context.Background(), stream); err != nil {
				t.Fatalf("Collect: %v", err)
			}
			if requests.Load() != 2 {
				t.Fatalf("upstream HTTP requests = %d, want 2 (one per credential)", requests.Load())
			}
			prepares, inputs, dispositions, _, events := control.snapshot()
			if prepares != 2 {
				t.Fatalf("prepared-send callback calls = %d, want 2 (new ordinal before rotation)", prepares)
			}
			if len(inputs) != 2 || inputs[0].ProviderAccountRef != "c0" || inputs[1].ProviderAccountRef != "c1" {
				t.Fatalf("provider account refs = %#v, want c0 then c1", inputs)
			}
			if inputs[0].RequestDigest != inputs[1].RequestDigest {
				t.Fatalf("the retry must bind the same final request digest: %q != %q", inputs[0].RequestDigest, inputs[1].RequestDigest)
			}
			if len(dispositions) != 1 || dispositions[0].State != billing.SendDispositionProvenUnpaid {
				t.Fatalf("proven-unpaid receipt dispositions = %#v, want one", dispositions)
			}
			if got := strings.Join(events, ","); got != "prepare:1,disposition:proven_unpaid,prepare:2" {
				t.Fatalf("prepared-send order = %q, want the disposition acknowledged before the next ordinal", got)
			}
		})
	})

	t.Run("redirect", func(t *testing.T) {
		for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			t.Run(http.StatusText(status), func(t *testing.T) {
				var requests atomic.Int32
				var redirected atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					if r.URL.Path == "/v1/redirected" {
						redirected.Add(1)
						w.WriteHeader(http.StatusOK)
						return
					}
					http.Redirect(w, r, "/v1/redirected", status)
				}))
				t.Cleanup(srv.Close)

				control := &bf403Control{}
				be := bf403NewBackend(srv, bf403Profile(), new(2))
				ctx := billing.WithPreparedSendControl(context.Background(), control)
				if _, err := be.Open(ctx, bf403Call(true), bf403Candidate()); err == nil {
					t.Fatal("expected the redirect to surface as an error")
				}
				if requests.Load() != 1 || redirected.Load() != 0 {
					t.Fatalf("requests=%d redirected=%d, want 1/0 (no redirected paid POST)", requests.Load(), redirected.Load())
				}
				prepares, _, _, _, _ := control.snapshot()
				if prepares != 1 {
					t.Fatalf("prepared-send callback calls = %d, want 1", prepares)
				}
			})
		}
	})

	t.Run("reasoning", func(t *testing.T) {
		t.Run("reasoning_inclusive_cap", func(t *testing.T) {
			var body atomic.Value
			handler := refbackend.NewHandler(refbackend.Config{OnRequestBody: func(raw []byte) {
				body.Store(append([]byte(nil), raw...))
			}})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)

			control := &bf403Control{}
			be := bf403NewBackend(srv, bf403Profile(), nil)
			call := bf403Call(true)
			capTokens := 64
			call.Options.MaxOutputTokens = &capTokens
			ctx := billing.WithPreparedSendControl(context.Background(), control)
			stream, err := be.Open(ctx, call, bf403Candidate())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if _, err := aipapi.Collect(context.Background(), stream); err != nil {
				t.Fatalf("Collect: %v", err)
			}
			raw, ok := body.Load().([]byte)
			if !ok {
				t.Fatal("request body was not captured")
			}
			decoded := bf403DecodeBody(t, raw)
			if decoded["max_completion_tokens"] != float64(64) {
				t.Fatalf("max_completion_tokens = %#v, want 64; body=%s", decoded["max_completion_tokens"], raw)
			}
			if _, present := decoded["max_tokens"]; present {
				t.Fatalf("reasoning-inclusive profile must not serialize max_tokens; body=%s", raw)
			}
		})

		t.Run("non_reasoning_cap", func(t *testing.T) {
			var body atomic.Value
			handler := refbackend.NewHandler(refbackend.Config{OnRequestBody: func(raw []byte) {
				body.Store(append([]byte(nil), raw...))
			}})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)

			control := &bf403Control{}
			be := bf403NewBackend(srv, bf403NonReasoningProfile(), nil)
			call := bf403Call(true)
			capTokens := 64
			call.Options.MaxOutputTokens = &capTokens
			ctx := billing.WithPreparedSendControl(context.Background(), control)
			stream, err := be.Open(ctx, call, bf403Candidate())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if _, err := aipapi.Collect(context.Background(), stream); err != nil {
				t.Fatalf("Collect: %v", err)
			}
			raw, ok := body.Load().([]byte)
			if !ok {
				t.Fatal("request body was not captured")
			}
			decoded := bf403DecodeBody(t, raw)
			if decoded["max_tokens"] != float64(64) {
				t.Fatalf("max_tokens = %#v, want 64; body=%s", decoded["max_tokens"], raw)
			}
			if _, present := decoded["max_completion_tokens"]; present {
				t.Fatalf("non-reasoning profile must not serialize max_completion_tokens; body=%s", raw)
			}
		})

		t.Run("client_fallback", func(t *testing.T) {
			var requests atomic.Int32
			handler := refbackend.NewHandler(refbackend.Config{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)

			profile := bf403Profile()
			profile.CatalogOutputTokens = 0
			profile.AllowClientOutputFallback = true
			control := &bf403Control{}
			be := bf403NewBackend(srv, profile, nil)
			decoded, err := chatfrontend.DecodeChatRequest([]byte(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}],"stream":true,"max_completion_tokens":64}`), chatfrontend.DecodeOptions{RouteSelector: "openai:gpt-4o-mini"})
			if err != nil {
				t.Fatal(err)
			}
			ctx := billing.WithPreparedSendControl(context.Background(), control)
			stream, err := be.Open(ctx, *decoded.Call, bf403Candidate())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if _, err := aipapi.Collect(context.Background(), stream); err != nil {
				t.Fatalf("Collect: %v", err)
			}
			if requests.Load() != 1 {
				t.Fatalf("upstream HTTP requests = %d, want 1", requests.Load())
			}
			prepares, inputs, _, _, _ := control.snapshot()
			if prepares != 1 || len(inputs) != 1 {
				t.Fatalf("prepared-send inputs = %d/%d, want 1/1", prepares, len(inputs))
			}
			if inputs[0].CatalogOutputCeiling.Present {
				t.Fatalf("catalog output ceiling = %#v, want absent for the explicit fallback", inputs[0].CatalogOutputCeiling)
			}
			if !inputs[0].TransmittedOutputCap.Present || inputs[0].TransmittedOutputCap.Tokens != 64 || !inputs[0].OutputCapEnforced {
				t.Fatalf("transmitted fallback facts = %#v enforced=%v, want present 64 enforced", inputs[0].TransmittedOutputCap, inputs[0].OutputCapEnforced)
			}
		})

		t.Run("unknown_semantics", func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			control := &bf403Control{}
			be := bf403NewBackend(srv, bf403NonReasoningProfile(), nil)
			call := bf403Call(true)
			call.Options.ReasoningEffort = "high"
			ctx := billing.WithPreparedSendControl(context.Background(), control)
			_, err := be.Open(ctx, call, bf403Candidate())
			if err == nil {
				t.Fatal("expected reasoning effort to be refused without a reasoning-inclusive cap")
			}
			if requests.Load() != 0 {
				t.Fatalf("upstream HTTP requests = %d, want 0 for unknown semantics", requests.Load())
			}
			prepares, _, _, _, _ := control.snapshot()
			if prepares != 0 {
				t.Fatalf("the unknown semantics must be refused before the callback, got %d prepares", prepares)
			}
			// D1a: this branch also runs before the POST, but it deliberately does
			// NOT claim the no-dispatch sentinel. Widening the sentinel is a
			// reviewed ordering decision made one branch at a time; the fail-safe
			// default keeps such a call held.
			if errors.Is(err, billing.ErrPreparedSendNotDispatched) {
				t.Fatalf("the unknown-semantics refusal claims the pre-send sentinel; add it deliberately: %v", err)
			}
		})

		t.Run("media_refusal_claims_pre_send_sentinel", func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			control := &bf403Control{}
			be := bf403NewBackend(srv, bf403Profile(), nil)
			call := bf403Call(true)
			call.Items[0].Content = append(call.Items[0].Content, aipapi.ContentPart{
				Kind: aipapi.ContentPartImageRef, ImageRef: "https://example.invalid/probe.png", ImageMIME: "image/png",
			})
			ctx := billing.WithPreparedSendControl(context.Background(), control)
			_, err := be.Open(ctx, call, bf403Candidate())
			if err == nil {
				t.Fatal("expected the media shape to be refused")
			}
			if requests.Load() != 0 {
				t.Fatalf("upstream HTTP requests = %d, want 0 for the media refusal", requests.Load())
			}
			prepares, _, _, _, _ := control.snapshot()
			if prepares != 0 {
				t.Fatalf("the media refusal must precede the callback, got %d prepares", prepares)
			}
			// The sentinel is the adapter's positive no-send proof. It must be
			// both the sentinel and the prepared-send class, so the runtime keeps
			// its existing terminal classification.
			if !errors.Is(err, billing.ErrPreparedSendNotDispatched) {
				t.Fatalf("media refusal err = %v, want the pre-send sentinel", err)
			}
			if !errors.Is(err, billing.ErrPreparedSendRefused) {
				t.Fatalf("the sentinel left the prepared-send refusal class: %v", err)
			}
		})
	})

	t.Run("receipt_ack", func(t *testing.T) {
		var requests atomic.Int32
		ok := refbackend.NewHandler(refbackend.Config{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if bf403Bearer(r) == "sk-bad" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"invalid api key","type":"invalid_request_error","code":"invalid_api_key"}}`))
				return
			}
			ok.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)

		control := &bf403Control{ackErr: errors.New("receipt acknowledgement lost")}
		be := backend.New(backend.Config{
			BaseURL: srv.URL + "/v1", APIKey: "sk-bad", APIKeys: []string{"sk-bad", "sk-ok"},
			HTTPClient: srv.Client(), SDKMaxRetries: new(2), FinancialProfile: bf403Profile(),
		})
		ctx := billing.WithPreparedSendControl(context.Background(), control)
		if _, err := be.Open(ctx, bf403Call(true), bf403Candidate()); err == nil {
			t.Fatal("expected the lost receipt acknowledgement to abort")
		}
		if requests.Load() != 1 {
			t.Fatalf("upstream HTTP requests = %d, want 1 (no send without an acknowledged unpaid receipt)", requests.Load())
		}
		prepares, _, dispositions, committed, events := control.snapshot()
		if prepares != 1 {
			t.Fatalf("prepared-send callback calls = %d, want 1", prepares)
		}
		if len(dispositions) != 1 || dispositions[0].State != billing.SendDispositionProvenUnpaid {
			t.Fatalf("proven-unpaid receipt dispositions = %#v, want one", dispositions)
		}
		if !committed {
			t.Fatal("the fake receipt must have committed before its acknowledgement was lost")
		}
		if got := strings.Join(events, ","); got != "prepare:1,disposition:proven_unpaid" {
			t.Fatalf("prepared-send order = %q, want no send or fresh ordinal after the lost acknowledgement", got)
		}
	})
}

// bf403ContextEnd mirrors the runtime owner's pre-authorization context end. The
// owner returns it by pointer, and the runtime recognizes that exact identity
// before it restores the context error and keeps the leaf failover-eligible.
type bf403ContextEnd struct{ cause error }

func (e *bf403ContextEnd) Error() string {
	return "context ended before authorization: " + e.cause.Error()
}

func (e *bf403ContextEnd) Unwrap() []error { return []error{billing.ErrPreparedSendRefused, e.cause} }

// bf403ErrControl returns one fixed owner error from PrepareSend and counts calls.
type bf403ErrControl struct {
	err      error
	prepares atomic.Int32
}

func (c *bf403ErrControl) PrepareSend(_ context.Context, _ billing.PreparedSendInput) (billing.PreparedSendReceipt, error) {
	c.prepares.Add(1)
	return billing.PreparedSendReceipt{}, c.err
}

func (c *bf403ErrControl) RecordSendDisposition(_ context.Context, _ billing.PreparedSendReceipt, _ billing.PreparedSendDisposition) error {
	return nil
}

// bf403OwnerOpen opens the real OpenAI Chat adapter under a control that returns
// ownerErr from PrepareSend, with a single credential or a two-credential pool.
func bf403OwnerOpen(t *testing.T, pool bool, ownerErr error) (*bf403ErrControl, int32, error) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"must not be sent","type":"server_error"}}`))
	}))
	t.Cleanup(srv.Close)
	cfg := backend.Config{
		BaseURL: srv.URL + "/v1", APIKey: "sk-a", HTTPClient: srv.Client(),
		SDKMaxRetries: new(0), FinancialProfile: bf403Profile(),
	}
	if pool {
		cfg.APIKeys = []string{"sk-a", "sk-b"}
	}
	control := &bf403ErrControl{err: ownerErr}
	ctx := billing.WithPreparedSendControl(context.Background(), control)
	_, err := backend.New(cfg).Open(ctx, bf403Call(true), bf403Candidate())
	return control, requests.Load(), err
}

func TestFinancialSafetyBF403OwnerErrorIdentity(t *testing.T) {
	for _, pool := range []bool{false, true} {
		name := "single_credential"
		if pool {
			name = "credential_pool"
		}
		t.Run(name, func(t *testing.T) {
			t.Run("pre_authorization_context_end_keeps_identity", func(t *testing.T) {
				end := &bf403ContextEnd{cause: context.DeadlineExceeded}
				control, requests, err := bf403OwnerOpen(t, pool, end)
				if err != error(end) {
					t.Fatalf("Open error = %v (%T), want the owner's exact pre-authorization context end", err, err)
				}
				if control.prepares.Load() != 1 {
					t.Fatalf("PrepareSend calls = %d, want 1", control.prepares.Load())
				}
				if requests != 0 {
					t.Fatalf("upstream HTTP requests = %d, want 0 before authorization", requests)
				}
			})
			t.Run("financial_refusal_with_context_error_keeps_identity", func(t *testing.T) {
				refusal := fmt.Errorf("%w: authorize: %w", billing.ErrPreparedSendRefused,
					errors.Join(context.DeadlineExceeded, errors.New("registered financial cause")))
				_, requests, err := bf403OwnerOpen(t, pool, refusal)
				if err != refusal {
					t.Fatalf("Open error = %v, want the owner's exact financial refusal", err)
				}
				if !errors.Is(err, billing.ErrPreparedSendRefused) {
					t.Fatalf("error = %v, want ErrPreparedSendRefused", err)
				}
				if requests != 0 {
					t.Fatalf("upstream HTTP requests = %d, want 0", requests)
				}
			})
			t.Run("owner_error_without_refusal_is_wrapped_refused", func(t *testing.T) {
				plain := errors.New("owner rejected the facts without a refusal identity")
				_, requests, err := bf403OwnerOpen(t, pool, plain)
				if !errors.Is(err, billing.ErrPreparedSendRefused) || !errors.Is(err, plain) {
					t.Fatalf("error = %v, want refusal wrapping the owner error", err)
				}
				if requests != 0 {
					t.Fatalf("upstream HTTP requests = %d, want 0", requests)
				}
			})
		})
	}
}
