package openairesponses_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/largebody"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"gopkg.in/yaml.v3"
)

func TestApplicationMetadata_DefaultIgnoresBodySessionCarriers(t *testing.T) {
	t.Parallel()
	body := `{"model":"gpt-4o","input":"hi","metadata":{"aip_session_id":"private","aip_resume_token":"` +
		strings.Repeat("x", aipapi.MaxResumeTokenBytes+1) + `"}}`
	h := http.Header{}
	h.Set(sessionwire.HeaderAuthoritativeSessionID, "header-session")
	h.Set(sessionwire.HeaderResumeToken, "header-token")
	decoded, err := openairesponses.DecodeCreateRequest([]byte(body), openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o",
		Headers:       h,
	})
	if err != nil {
		t.Fatal(err)
	}
	session := decoded.Call.Session
	if session.AuthoritativeSessionID != "header-session" || session.ResumeToken != "header-token" {
		t.Fatalf("proxy session did not use header authority: %+v", session)
	}
}

func TestApplicationMetadata_ResponsesUpstreamCarriesOnlyApplicationKeys(t *testing.T) {
	t.Parallel()
	body := `{"model":"gpt-4o","input":"hi","Metadata":{"campaign":"spring","aip_session_id":"private","aip_resume_token":"private","aip_other":"private"}}`
	decoded, err := openairesponses.DecodeCreateRequest([]byte(body), openairesponses.DecodeOptions{RouteSelector: "stub:gpt-4o"})
	if err != nil {
		t.Fatal(err)
	}
	if session := decoded.Call.Session; session.AuthoritativeSessionID != "" || session.ResumeToken != "" {
		t.Error("body metadata established proxy session authority by default")
	}
	for _, raw := range decoded.Call.Extensions {
		if strings.Contains(string(raw), "private") {
			t.Fatalf("reserved metadata entered a backend extension: %s", raw)
		}
	}
	params, err := backend.ParamsForCall(decoded.Call, routing.AttemptCandidate{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	var sent struct {
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(b, &sent); err != nil {
		t.Fatal(err)
	}
	if len(sent.Metadata) != 1 || sent.Metadata["campaign"] != "spring" {
		t.Fatalf("upstream metadata = %+v, want only campaign=spring", sent.Metadata)
	}
}

func TestApplicationMetadata_ReservedFieldsReplayWithMountPolicy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		allow     bool
		wantID    string
		wantToken string
	}{
		{name: "default"},
		{name: "opt in", allow: true, wantID: "body-session", wantToken: "body-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := `{"model":"gpt-4o","input":"message long enough for retained capture","metadata":{"campaign":"spring","aip_session_id":"body-session","aip_resume_token":"body-token"}}`
			var session aipapi.SessionRef
			exec := &lane1TestAssessorExecutor{
				canonicalExecFunc: func(_ context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
					session = call.Session
					return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventResponseFinished}}), nil
				},
			}
			var pluginConfig yaml.Node
			if err := yaml.Unmarshal([]byte("allow_body_session_metadata: "+strconv.FormatBool(tc.allow)), &pluginConfig); err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			if err := openairesponses.Mount(mux, aipsdk.FrontendMountOptions{
				Exec:         exec,
				DefaultRoute: "stub:gpt-4o",
				LargePayload: frontendpipe.LargePayloadConfig{Enabled: true, ThresholdBytes: 1},
				PluginCfg:    pluginConfig,
			}); err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)))
			if w.Code != http.StatusOK || session.AuthoritativeSessionID != tc.wantID || session.ResumeToken != tc.wantToken {
				t.Fatalf("status=%d session=%+v body=%s", w.Code, session, w.Body.String())
			}
			if exec.executeLargeCalls.Load() != 0 {
				t.Fatal("retained body with reserved metadata was sent directly")
			}
		})
	}
}

func TestApplicationMetadata_RetainedProofUsesNamedHeadersAndCanonicalIdentity(t *testing.T) {
	t.Parallel()
	profile := openairesponses.NewProfile()
	const body = `{"model":"gpt-4o","input":"hello","metadata":{"campaign":"spring"}}`
	const route = "stub:gpt-4o"
	headerNames := aipsdk.HTTPHeaders{
		SessionID:   []string{"X-Operator-Session"},
		ResumeToken: []string{"X-Operator-Resume"},
	}
	h := http.Header{}
	h.Set("X-Operator-Session", "session-header")
	h.Set("X-Operator-Resume", "resume-header")
	input := defaultProofInput([]byte(body), route, h)
	input.HTTPHeaders = headerNames
	proof, err := profile.CompileProof(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	session := proof.Proof().Session
	if session.AuthoritativeSessionID != "session-header" || session.ResumeToken.Reveal() != "resume-header" {
		t.Fatalf("retained proof missed named headers: %+v", session)
	}
	decoded, err := openairesponses.DecodeCreateRequest([]byte(body), openairesponses.DecodeOptions{
		RouteSelector: route, Headers: h, HTTPHeaders: headerNames,
	})
	if err != nil {
		t.Fatal(err)
	}
	if proof.Proof().Identity.Sum() != largebody.CanonicalCallIdentity(decoded.Call).Sum() {
		t.Fatal("application metadata changed canonical and retained identity differently")
	}

	reserved := defaultProofInput([]byte(`{"model":"gpt-4o","input":"hello","metadata":{"aip_unused":""}}`), route, nil)
	_, err = profile.CompileProof(t.Context(), reserved)
	if !errors.Is(err, largebody.ErrBodySessionMetadataRejected) {
		t.Fatalf("proof accepted an empty reserved field: %v", err)
	}
}
