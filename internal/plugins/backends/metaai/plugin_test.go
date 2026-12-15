package metaai_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/metaai"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const responsesStreamSSE = "event: response.created\n" +
	`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_1","object":"response","created_at":1715620000,"status":"in_progress","model":"muse-spark-1.3","output":[]}}` + "\n\n" +
	"event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","sequence_number":1,"item_id":"msg_1","output_index":0,"content_index":0,"delta":"ok"}` + "\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","sequence_number":2,"response":{"id":"resp_1","object":"response","created_at":1715620000,"status":"completed","model":"muse-spark-1.3","output":[{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[]}]}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}` + "\n\n"

const responsesJSON = `{"id":"resp_1","object":"response","created_at":1715620000,"status":"completed","model":"muse-spark-1.3","output":[{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hello from meta","annotations":[]}]}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`

func responsesCall(streaming bool) aipapi.Call {
	transport := aipapi.TransportModeNonStreaming
	delivery := aipapi.DeliveryModeNonStreaming
	if streaming {
		transport = aipapi.TransportModeStreaming
		delivery = aipapi.DeliveryModeStreaming
	}
	return aipapi.Call{
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "question"}}}},
		Invocation: aipapi.Invocation{
			Operation:     aipapi.OperationOpenAIResponses,
			DeliveryMode:  delivery,
			TransportMode: transport,
		},
	}
}

func TestIDAndDefaultBaseURL(t *testing.T) {
	t.Parallel()
	if backend.ID != "meta-ai" {
		t.Fatalf("ID = %q, want meta-ai", backend.ID)
	}
	if backend.DefaultBaseURL != "https://api.meta.ai/v1" {
		t.Fatalf("DefaultBaseURL = %q, want https://api.meta.ai/v1", backend.DefaultBaseURL)
	}
}

func TestLoadModelsEnumeratesOnlyTextModelsWithMetaAIPrefix(t *testing.T) {
	t.Parallel()
	var gotAuth atomic.Pointer[string]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Method != http.MethodGet {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		gotAuth.Store(&auth)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[
			{"id":"muse-wonder-1.0","object":"model","created":1715620000,"owned_by":"meta"},
			{"id":"muse-spark-1.3","object":"model","created":1715620000,"owned_by":"meta"},
			{"id":"muse-spark-1.3-contributor","object":"model","created":1715620000,"owned_by":"meta"},
			{"id":"muse-ember-1.1","object":"model","created":1715620000,"owned_by":"meta"},
			{"id":"muse-image-1.0","object":"model","created":1715620000,"owned_by":"meta"},
			{"id":"muse-voice-transcribe-1.0","object":"model","created":1715620000,"owned_by":"meta"},
			{"id":"sam-3.1","object":"model","created":1715620000,"owned_by":"meta"}
		]}`)
	}))
	t.Cleanup(srv.Close)

	be := backend.New(backend.Config{BaseURL: srv.URL + "/v1", APIKey: "env-key", HTTPClient: srv.Client()})
	if len(be.BackendPrefixes) != 1 || be.BackendPrefixes[0] != "meta-ai" {
		t.Fatalf("BackendPrefixes = %#v, want [meta-ai]", be.BackendPrefixes)
	}
	if be.ModelInventory == nil {
		t.Fatal("ModelInventory is nil")
	}
	snap, err := be.ModelInventory.LoadModels(context.Background())
	if err != nil {
		t.Fatalf("LoadModels: %v", err)
	}
	if auth := gotAuth.Load(); auth == nil || *auth != "Bearer env-key" {
		t.Fatalf("models Authorization = %v, want Bearer env-key", auth)
	}
	wantNative := []string{"muse-wonder-1.0", "muse-spark-1.3", "muse-spark-1.3-contributor", "muse-ember-1.1"}
	if len(snap.Models) != len(wantNative) {
		t.Fatalf("models = %+v, want natives %v (image/voice/sam must not be advertised)", snap.Models, wantNative)
	}
	for i, native := range wantNative {
		if snap.Models[i].NativeID != native {
			t.Fatalf("models[%d].NativeID = %q, want %q", i, snap.Models[i].NativeID, native)
		}
		if want := "meta-ai/" + native; snap.Models[i].CanonicalID != want {
			t.Fatalf("models[%d].CanonicalID = %q, want %q", i, snap.Models[i].CanonicalID, want)
		}
	}
	// Filtered-out models must stay observable in the snapshot warnings
	// instead of vanishing silently from the listing.
	joinedWarnings := strings.Join(snap.Warnings, "\n")
	for _, filteredID := range []string{"muse-image-1.0", "muse-voice-transcribe-1.0", "sam-3.1"} {
		if !strings.Contains(joinedWarnings, filteredID) {
			t.Errorf("snapshot warnings %q do not name filtered model %q", joinedWarnings, filteredID)
		}
	}
}

func TestOpenResponsesNonStreaming(t *testing.T) {
	t.Parallel()
	var gotPath, gotAuth, gotModel atomic.Pointer[string]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		path, auth := r.URL.Path, r.Header.Get("Authorization")
		gotPath.Store(&path)
		gotAuth.Store(&auth)
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"model":"muse-spark-1.3"`) {
			m := "muse-spark-1.3"
			gotModel.Store(&m)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, responsesJSON)
	}))
	t.Cleanup(srv.Close)

	zero := 0
	be := backend.New(backend.Config{BaseURL: srv.URL + "/v1", APIKey: "env-key", HTTPClient: srv.Client(), SDKMaxRetries: &zero})
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: "muse-spark-1.3"}}
	stream, err := be.Open(context.Background(), responsesCall(false), cand)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	collected, err := aipapi.Collect(context.Background(), stream)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if got := collected.Text.String(); got != "hello from meta" {
		t.Fatalf("text = %q, want hello from meta", got)
	}
	if p := gotPath.Load(); p == nil || *p != "/v1/responses" {
		t.Fatalf("path = %v, want /v1/responses", p)
	}
	if auth := gotAuth.Load(); auth == nil || *auth != "Bearer env-key" {
		t.Fatalf("Authorization = %v, want Bearer env-key", auth)
	}
	if m := gotModel.Load(); m == nil {
		t.Fatal("request body did not carry native model muse-spark-1.3")
	}
}

func TestOpenForwardsTextFormatTopLogprobsAndPromptCacheKey(t *testing.T) {
	t.Parallel()
	var gotBody atomic.Pointer[string]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		s := string(body)
		gotBody.Store(&s)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, responsesJSON)
	}))
	t.Cleanup(srv.Close)

	zero := 0
	be := backend.New(backend.Config{BaseURL: srv.URL + "/v1", APIKey: "env-key", HTTPClient: srv.Client(), SDKMaxRetries: &zero})
	call := responsesCall(false)
	call.PromptCacheKey = "cache-123"
	call.Options.Verbosity = aipapi.VerbosityLow
	// Real Responses-frontend carrier shapes: the controls key carries the
	// boolean presence marker while the numeric count rides the extra-body
	// carrier; the adapter must forward the number, never the marker.
	call.Extensions = map[string]jsoncodec.RawMessage{
		"nvidia.extra_body.text":           jsoncodec.RawMessage(`{"format":{"type":"json_schema","name":"answer","schema":{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"strict":true},"strict":true}}`),
		"aip.openai.controls.top_logprobs": jsoncodec.RawMessage(`true`),
		"nvidia.extra_body.top_logprobs":   jsoncodec.RawMessage(`5`),
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: "muse-spark-1.3"}}
	stream, err := be.Open(context.Background(), call, cand)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	body := gotBody.Load()
	if body == nil {
		t.Fatal("no upstream request captured")
	}
	for _, want := range []string{
		`"format":{"type":"json_schema","name":"answer"`,
		`"verbosity":"low"`,
		`"top_logprobs":5`,
		`"prompt_cache_key":"cache-123"`,
	} {
		if !strings.Contains(*body, want) {
			t.Errorf("upstream body missing %s\nbody: %s", want, *body)
		}
	}
	if strings.Contains(*body, `"top_logprobs":true`) {
		t.Errorf("upstream body carries boolean top_logprobs presence marker instead of the numeric value\nbody: %s", *body)
	}
}

func TestOpenSkipsNullTextFormat(t *testing.T) {
	t.Parallel()
	var gotBody atomic.Pointer[string]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		s := string(body)
		gotBody.Store(&s)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, responsesJSON)
	}))
	t.Cleanup(srv.Close)

	zero := 0
	be := backend.New(backend.Config{BaseURL: srv.URL + "/v1", APIKey: "env-key", HTTPClient: srv.Client(), SDKMaxRetries: &zero})
	call := responsesCall(false)
	call.Extensions = map[string]jsoncodec.RawMessage{
		"nvidia.extra_body.text": jsoncodec.RawMessage(`{"format":null}`),
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: "muse-spark-1.3"}}
	stream, err := be.Open(context.Background(), call, cand)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	body := gotBody.Load()
	if body == nil {
		t.Fatal("no upstream request captured")
	}
	if strings.Contains(*body, `"format":null`) {
		t.Errorf("upstream body carries null text.format instead of omitting it\nbody: %s", *body)
	}
}

func TestOpenResponsesStreaming(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, responsesStreamSSE)
	}))
	t.Cleanup(srv.Close)

	zero := 0
	be := backend.New(backend.Config{BaseURL: srv.URL + "/v1", APIKey: "env-key", HTTPClient: srv.Client(), SDKMaxRetries: &zero})
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: "meta-ai/muse-spark-1.3"}}
	stream, err := be.Open(context.Background(), responsesCall(true), cand)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	collected, err := aipapi.Collect(context.Background(), stream)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if got := collected.Text.String(); got != "ok" {
		t.Fatalf("text = %q, want ok", got)
	}
}
