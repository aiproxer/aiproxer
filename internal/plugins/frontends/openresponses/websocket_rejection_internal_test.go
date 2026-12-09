package openresponses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func wsRejectionContext(tb testing.TB, blocked bool) context.Context {
	tb.Helper()
	ctx := tb.Context()
	if blocked {
		set := coreauth.NewBlockSet(nil, nil)
		key := coreauth.BlockKey{Kind: coreauth.CredentialBlock, ID: "ws-key"}
		if _, err := set.Put(key, "", 0); err != nil {
			tb.Fatal(err)
		}
		return coreauth.WithBlockAdmission(ctx, set, scope.PrincipalScopeView{CredentialID: scope.Known(key.ID)})
	}
	denial, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonRate})
	if err != nil {
		tb.Fatal(err)
	}
	handler := httpcontract.WithIngressAdmission(
		func(_ context.Context, in usagelimit.IngressAdmissionInput) (usagelimit.IngressReceipt, error) {
			if in.Operation != usagelimit.IngressInference {
				tb.Fatalf("admission operation = %v, want inference", in.Operation)
			}
			return usagelimit.IngressReceipt{}, denial
		},
		http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { ctx = r.Context() }),
	)
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil))
	return ctx
}

func wsLargeRejectedFrame(payloadBytes int, parent string) string {
	return `{"type":"response.create","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + strings.Repeat("x", payloadBytes) + `"}]}],"previous_response_id":"` + parent + `"}`
}

func TestWebSocketRejectionEvictsOnlyValidReferencedParent(t *testing.T) {
	parent := aipcont.ResponseID("resp_" + strings.Repeat("A", aipcont.MaxResponseIDLength-len("resp_")))
	unrelated := aipcont.ResponseID("resp_" + strings.Repeat("B", 24))
	ref := `"previous_response_id":"` + parent.String() + `"`
	padding := strings.Repeat(`\u0020`, aipcont.MaxResponseIDLength+1)
	cases := []struct {
		name, frame string
		evict       bool
	}{
		{"large_input", wsLargeRejectedFrame(1<<20, parent.String()), true},
		{"escaped_trimmed_id", `{"previous_response_\u0069d":"\t\u2003\u0072` + parent.String()[1:] + `\r\n\u00a0"}`, true},
		{"long_padding", `{"previous_response_id":"` + padding + parent.String() + padding + `"}`, true},
		{"max_value_depth", `{` + ref + `,"input":` + strings.Repeat("[", 10000) + "0" + strings.Repeat("]", 10000) + `}`, true},
		{"excess_value_depth", `{` + ref + `,"input":` + strings.Repeat("[", 10001) + "0" + strings.Repeat("]", 10001) + `}`, false},
		{"nested_duplicate", `{` + ref + `,"input":{"a":1,"a":2}}`, true},
		{"large_nested_key", `{` + ref + `,"input":{"` + strings.Repeat("x", 1<<20) + `":0}}`, true},
		{"invalid_utf8_in_input", `{` + ref + `,"input":"` + "\xff" + `"}`, true},
		{"duplicate_reference", `{` + ref + `,"previous_response_\u0069d":"` + unrelated.String() + `"}`, false},
		{"duplicate_other_field", `{` + ref + `,"input":1,"\u0069nput":2}`, false},
		{"duplicate_repaired_key", `{` + ref + `,"` + "\xff" + `":1,"\ufffd":2}`, false},
		{"trailing_value", `{` + ref + `} {}`, false},
		{"trailing_literal", `{` + ref + `} true`, false},
		{"malformed_suffix", `{` + ref + `,"input":[true,]}`, false},
		{"nested_reference", `{"input":{` + ref + `}}`, false},
		{"non_string_reference", `{"previous_response_id":{` + ref + `}}`, false},
		{"wrong_case", `{"PREVIOUS_RESPONSE_ID":"` + parent.String() + `"}`, false},
		{"oversized_id", `{"previous_response_id":"` + parent.String() + padding + `A"}`, false},
	}
	for _, rejection := range []struct {
		name    string
		blocked bool
		status  int
		code    string
	}{
		{"ingress", false, http.StatusTooManyRequests, "rate_limit_exceeded"},
		{"identity_block", true, http.StatusForbidden, "forbidden"},
	} {
		t.Run(rejection.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					ctx := wsRejectionContext(t, rejection.blocked)
					storeScope := aipcont.Scope{ConnectionID: "ws-test"}
					store := newWSLocalStore(storeScope, aipcont.DefaultStorageLimits())
					defer func() { _ = store.Close() }()
					for _, id := range []aipcont.ResponseID{parent, unrelated} {
						if err := store.PutTerminal(ctx, aipcont.ContinuationRecord{Scope: storeScope, ID: id, Terminal: true}); err != nil {
							t.Fatal(err)
						}
					}
					var envelope wsWireErrorEnvelope
					writes := 0
					session := &WSSession{writeText: func(data []byte) error {
						writes++
						return json.Unmarshal(data, &envelope)
					}}
					session.SetLocalContinuation(store, storeScope)
					runner := NewSessionRunner(SessionRunnerConfig{})
					if err := runner.HandleMessage(ctx, session, []byte(tc.frame)); err != nil {
						t.Fatal(err)
					}
					if writes != 1 || envelope.Type != "error" || envelope.Status != rejection.status || envelope.Error.Code != rejection.code {
						t.Fatalf("writes=%d envelope=%+v", writes, envelope)
					}
					_, err := store.Get(ctx, storeScope, parent)
					if tc.evict && !errors.Is(err, aipcont.ErrPreviousResponseNotFound) || !tc.evict && err != nil {
						t.Fatalf("parent lookup = %v, want evicted=%t", err, tc.evict)
					}
					if _, err := store.Get(ctx, storeScope, unrelated); err != nil {
						t.Fatalf("unrelated parent lost: %v", err)
					}
				})
			}
		})
	}
}

func BenchmarkWebSocketRejectionLargeFrame(b *testing.B) {
	runner := NewSessionRunner(SessionRunnerConfig{})
	parent := "resp_" + strings.Repeat("A", 24)
	ref := `"previous_response_id":"` + parent + `"`
	const large = 4 << 20
	cases := []struct{ name, frame string }{
		{"input=1024", wsLargeRejectedFrame(1<<10, parent)},
		{"input=4194304", wsLargeRejectedFrame(large, parent)},
		{"nested_key", `{` + ref + `,"input":{"` + strings.Repeat("x", large) + `":0}}`},
		{"escaped_padding", `{"previous_response_id":"` + strings.Repeat(`\u0020`, large/6) + parent + `"}`},
		{"trailing_literal", `{` + ref + `}true ` + strings.Repeat("x", large)},
	}
	for _, tc := range cases {
		frame := []byte(tc.frame)
		for _, enabled := range []bool{false, true} {
			b.Run(fmt.Sprintf("%s/store=%t", tc.name, enabled), func(b *testing.B) {
				ctx := wsRejectionContext(b, false)
				var last []byte
				writes := 0
				session := &WSSession{writeText: func(data []byte) error {
					last = data
					writes++
					return nil
				}}
				if enabled {
					storeScope := aipcont.Scope{ConnectionID: "ws-bench"}
					store := newWSLocalStore(storeScope, aipcont.DefaultStorageLimits())
					defer func() { _ = store.Close() }()
					if err := store.PutTerminal(ctx, aipcont.ContinuationRecord{Scope: storeScope, ID: "resp_" + aipcont.ResponseID(strings.Repeat("B", 24)), Terminal: true}); err != nil {
						b.Fatal(err)
					}
					session.SetLocalContinuation(store, storeScope)
				}
				b.ReportAllocs()
				for b.Loop() {
					if err := runner.HandleMessage(ctx, session, frame); err != nil {
						b.Fatal(err)
					}
				}
				var envelope wsWireErrorEnvelope
				if err := json.Unmarshal(last, &envelope); err != nil {
					b.Fatal(err)
				}
				if writes != b.N || envelope.Type != "error" || envelope.Status != http.StatusTooManyRequests || envelope.Error.Code != "rate_limit_exceeded" {
					b.Fatalf("writes=%d envelope=%+v", writes, envelope)
				}
			})
		}
	}
}
