package openairesponses_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	front "github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	refbackend "github.com/aiproxer/aiproxer/internal/refbackend/openairesponses"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
)

func TestSDKContinuationOnStandardMount(t *testing.T) {
	var sent sync.Map
	upstream := httptest.NewServer(refbackend.NewHandler(refbackend.Config{
		OnRequestBody: func(b []byte) { sent.Store("body", string(b)) },
	}))
	t.Cleanup(upstream.Close)
	ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "unused", nil)
	ex.Backends["stub"] = backend.New(backend.Config{BaseURL: upstream.URL + "/v1", APIKey: "sk-test"})
	store := aipcont.NewMemoryStore()
	t.Cleanup(func() { _ = store.Close() })
	mux := http.NewServeMux()
	if err := front.Mount(mux, aipsdk.FrontendMountOptions{Exec: ex, DefaultRoute: "stub:gpt-4o-mini", ContinuationStore: store}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scoped := scope.WithScope(r.Context(), scope.PrincipalScopeView{
			TenantID:    scope.Known("tenant"),
			PrincipalID: scope.Known(r.Header.Get("X-Test-Principal")),
			Origin:      scope.OriginClient,
		})
		mux.ServeHTTP(w, r.WithContext(scoped))
	}))
	t.Cleanup(server.Close)
	client := openai.NewClient(option.WithAPIKey("sk-test"), option.WithBaseURL(server.URL+"/v1/"), option.WithHTTPClient(server.Client()))
	alice := option.WithHeader("X-Test-Principal", "alice")
	p := responses.ResponseNewParams{Model: "gpt-4o-mini", Store: openai.Bool(true)}
	p.Input.OfString = openai.String("first turn")
	p.Instructions = openai.String("first turn instructions")
	first, err := client.Responses.New(t.Context(), p, alice)
	if err != nil || first.ID == "" || first.OutputText() == "" {
		t.Fatalf("first Responses create = %+v, err = %v", first, err)
	}
	sent.Delete("body")
	p.Store = openai.Bool(false)
	p.PreviousResponseID = openai.String(first.ID)
	p.Input.OfString = openai.String("second turn")
	p.Instructions = openai.String("second turn instructions")
	_, err = client.Responses.New(t.Context(), p, option.WithHeader("X-Test-Principal", "bob"))
	var apiErr *openai.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || apiErr.Code != "previous_response_not_found" || apiErr.Param != "previous_response_id" {
		t.Fatalf("cross-principal create err = %+v", err)
	}
	if _, sent := sent.Load("body"); sent {
		t.Fatal("unknown previous response reached upstream")
	}
	stream := client.Responses.NewStreaming(t.Context(), p, alice)
	defer func() { _ = stream.Close() }()
	var completed responses.Response
	for stream.Next() {
		if e := stream.Current(); e.Type == "response.completed" {
			completed = e.Response
		}
	}
	if stream.Err() != nil || completed.ID == "" || completed.PreviousResponseID != first.ID {
		t.Fatalf("continuation response = %+v, err = %v", completed, stream.Err())
	}
	value, _ := sent.Load("body")
	raw, ok := value.(string)
	if !ok {
		t.Fatal("no continuation payload reached upstream")
	}
	if !strings.Contains(raw, first.OutputText()) || !strings.Contains(raw, "second turn instructions") || strings.Contains(raw, "first turn instructions") {
		t.Fatalf("incorrect continuation context: %s", raw)
	}
	var outgoing struct {
		Store *bool `json:"store"`
		Input []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal([]byte(raw), &outgoing); err != nil {
		t.Fatal(err)
	}
	if outgoing.Store == nil || *outgoing.Store || len(outgoing.Input) != 3 ||
		outgoing.Input[0].Role != "user" || outgoing.Input[1].Role != "assistant" || outgoing.Input[2].Role != "user" {
		t.Fatalf("incorrect continuation payload = %s", value)
	}
	p.PreviousResponseID = openai.String(completed.ID)
	sent.Delete("body")
	_, err = client.Responses.New(t.Context(), p, alice)
	if !errors.As(err, &apiErr) || apiErr.Code != "previous_response_not_found" {
		t.Fatalf("store=false unexpectedly created a continuation parent: %v", err)
	}
	if _, sent := sent.Load("body"); sent {
		t.Fatal("store=false response ID unexpectedly reached upstream as a continuation parent")
	}
	p.PreviousResponseID = param.Opt[string]{}
	p.Store = param.Opt[bool]{}
	defaultStored, err := client.Responses.New(t.Context(), p, alice)
	if err != nil {
		t.Fatal(err)
	}
	p.PreviousResponseID = openai.String(defaultStored.ID)
	if _, err := client.Responses.New(t.Context(), p, alice); err != nil {
		t.Fatalf("omitted store did not produce a usable parent: %v", err)
	}

	payload, ok := strings.CutPrefix(defaultStored.ID, "resp_aip_s_")
	if !ok || payload == "" {
		t.Fatalf("stored Response ID = %q", defaultStored.ID)
	}
	legacy, err := json.Marshal(map[string]string{
		"a": "old-internal-leg", "s": "old-internal-session", "c": "resp_" + payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	p.PreviousResponseID = openai.String("resp_aip_" + base64.RawURLEncoding.EncodeToString(legacy))
	if _, err = client.Responses.New(t.Context(), p, option.WithHeader("X-Test-Principal", "bob")); !errors.As(err, &apiErr) || apiErr.Code != "previous_response_not_found" {
		t.Fatalf("cross-principal legacy continuation err = %v", err)
	}
	resumed, err := client.Responses.New(t.Context(), p, alice)
	if err != nil || resumed.PreviousResponseID != defaultStored.ID {
		t.Fatalf("owner legacy continuation did not return opaque parent, err = %v", err)
	}
}
