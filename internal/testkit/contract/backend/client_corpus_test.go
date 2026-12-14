package backend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	coreruntime "github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/b2bualineage"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/standardplugins"
	"github.com/aiproxer/aiproxer/internal/testkit/contract/frontend"
	"github.com/aiproxer/aiproxer/internal/testkit/contract/semantic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

const clientCorpusDir = "../../../../testdata/clientcorpus"

var updateClientCorpus = flag.Bool("update-client-corpus", false, "regenerate client corpus canonical goldens")

type clientCapture struct {
	Client  string          `json:"client"`
	Version string          `json:"version"`
	Path    string          `json:"path"`
	Body    json.RawMessage `json:"body"`
}

type clientCorpusCase struct {
	fixture  string
	capture  clientCapture
	frontend string
	path     string
}

type clientCorpusGolden struct {
	WireBodySHA256 string            `json:"wire_body_sha256"`
	Call           aipapi.Call       `json:"call"`
	Invocation     aipapi.Invocation `json:"invocation"`
}

func TestClientCorpus_Producers(t *testing.T) {
	mounts := make(map[string]aipsdk.FrontendMount)
	for _, registration := range standardplugins.StandardBundle().Frontends {
		mounts[registration.ID] = registration.Mount
	}
	for _, tc := range clientCorpusCases(t) {
		t.Run(tc.fixture+"/"+tc.frontend, func(t *testing.T) {
			if mounts[tc.frontend] == nil {
				t.Fatalf("frontend %q is absent from the standard bundle", tc.frontend)
			}
			call := decodeClientCapture(t, tc, mounts[tc.frontend])
			call.ID = ""
			call.Session.ALegID = ""
			if tc.frontend == "openresponses" {
				call.Session.AuthoritativeSessionID = ""
			}
			var wire bytes.Buffer
			if err := json.Compact(&wire, tc.capture.Body); err != nil {
				t.Fatal(err)
			}
			golden := clientCorpusGolden{
				WireBodySHA256: fmt.Sprintf("%x", sha256.Sum256(wire.Bytes())),
				Call:           *call,
				Invocation:     call.Invocation,
			}
			got, err := json.MarshalIndent(golden, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, '\n')
			if *updateClientCorpus {
				if err := os.WriteFile(tc.goldenPath(), got, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(tc.goldenPath())
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(want, got) {
				t.Fatalf("canonical golden changed for %s %s\ngot:\n%s\nwant:\n%s", tc.capture.Client, tc.capture.Version, got, want)
			}
		})
	}
}

func clientCorpusCases(t *testing.T) []clientCorpusCase {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(clientCorpusDir, "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("load client captures: found %d: %v", len(files), err)
	}
	var cases []clientCorpusCase
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var capture clientCapture
		if err := json.Unmarshal(raw, &capture); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if capture.Client == "" || capture.Version == "" || len(bytes.TrimSpace(capture.Body)) == 0 {
			t.Fatalf("%s: client, version, and recorded body are required", file)
		}
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		switch {
		case capture.Path == "/v1/chat/completions":
			cases = append(cases, clientCorpusCase{name, capture, "openai-legacy", capture.Path})
		case capture.Path == "/v1/responses":
			cases = append(cases, clientCorpusCase{name, capture, "openai-responses", capture.Path})
			if name == "openai-sdk-responses" {
				cases = append(cases, clientCorpusCase{name, capture, "openresponses", "/openresponses" + capture.Path})
			}
		case capture.Path == "/v1/messages":
			cases = append(cases, clientCorpusCase{name, capture, "anthropic", capture.Path})
		case strings.HasPrefix(capture.Path, "/v1/models/"):
			cases = append(cases, clientCorpusCase{name, capture, "gemini", strings.Replace(capture.Path, "/v1/", "/v1beta/", 1)})
		default:
			t.Fatalf("%s: no producer for capture path %q", file, capture.Path)
		}
	}
	return cases
}

func (tc clientCorpusCase) goldenPath() string {
	return filepath.Join(clientCorpusDir, "canonical", tc.fixture+"."+tc.frontend+".json")
}

func decodeClientCapture(t *testing.T, tc clientCorpusCase, mount aipsdk.FrontendMount) *aipapi.Call {
	t.Helper()
	exec := &frontend.CapturingExecutor{Script: frontend.EventScript{Events: []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "ok"},
		{Kind: aipapi.EventResponseFinished},
	}}}
	h := frontend.MountedHarness{
		Descriptor:       semantic.SubjectDescriptor{ID: tc.frontend, Kind: semantic.KindFrontend},
		Mount:            mount,
		ExecutorBoundary: exec,
	}
	if err := h.Reset(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, bytes.NewReader(tc.capture.Body))
	req.Header.Set("Content-Type", "application/json")
	if tc.frontend == "openresponses" {
		req.Header.Set("X-AIP-Session-ID", "client-corpus")
	}
	rec := httptest.NewRecorder()
	h.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || len(exec.Calls) != 1 {
		t.Fatalf("%s %s did not produce one canonical call: status=%d calls=%d response=%s", tc.capture.Client, tc.capture.Version, rec.Code, len(exec.Calls), rec.Body)
	}
	call := exec.Calls[0]
	if err := call.Validate(); err != nil {
		t.Fatalf("invalid canonical call: %v", err)
	}
	return call
}

func TestClientCorpus_Consumers(t *testing.T) {
	reg := pluginreg.NewRegistry()
	keys := standardplugins.UpstreamAPIKeys{
		OpenAI: []string{"test-openai"}, Anthropic: []string{"test-anthropic"},
		Gemini: []string{"test-gemini"}, AlibabaTokenPlan: []string{"test-alibaba"},
		MetaAI: []string{"test-meta-ai"},
	}
	if err := standardplugins.InstallStandardBackendsOn(reg, keys); err != nil {
		t.Fatal(err)
	}
	probe := &standardProbe{}
	server := httptest.NewServer(countingHandler(probe, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "corpus request captured", http.StatusBadRequest)
	})))
	t.Cleanup(server.Close)

	cases := clientCorpusCases(t)
	for _, registration := range standardplugins.StandardBackendBundle(keys).Backends {
		kind := registration.ID
		t.Run(kind, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.fixture+"/"+tc.frontend, func(t *testing.T) {
					probe.Reset()
					backend, model := buildStandardFamily(t, reg, kind, server.URL, server.Client())
					call := readClientCorpusCall(t, tc)
					checkClientCorpusConsumption(t, probe, backend, kind, model, call)
					if tc.fixture == "aider" && probe.RequestCount() == 1 {
						requireAiderDirectiveInHistory(t, probe.LastRequest().Body)
					}
				})
			}
		})
	}
}

func readClientCorpusCall(t *testing.T, tc clientCorpusCase) aipapi.Call {
	t.Helper()
	raw, err := os.ReadFile(tc.goldenPath())
	if err != nil {
		t.Fatal(err)
	}
	var golden clientCorpusGolden
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	golden.Call.Invocation = golden.Invocation
	if err := golden.Call.Validate(); err != nil {
		t.Fatalf("invalid canonical golden: %v", err)
	}
	return golden.Call
}

func checkClientCorpusConsumption(t *testing.T, probe *standardProbe, backend execbackend.Backend, kind, model string, call aipapi.Call) {
	t.Helper()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fingerprintKey := []byte("client-corpus-test-key-0123456789")
	sessions, err := app.NewManager(memory.New(memory.Options{SimulateDurable: true}), app.NewRandGenerator(fingerprintKey),
		b2bualineage.New(store), app.ManagerConfig{FingerprintKey: fingerprintKey, StoreDurable: true})
	if err != nil {
		t.Fatal(err)
	}
	executor := coreruntime.NewExecutor(coreruntime.ExecutorConfig{
		Core:      coreruntime.CoreRuntime{Store: store, Backends: map[string]execbackend.Backend{kind: backend}},
		Extension: coreruntime.ExtensionRuntime{Bus: hooks.New(hooks.Config{})},
		Routing:   coreruntime.RoutingRuntime{MaxAttempts: 1},
		Security:  coreruntime.SecurityRuntime{SecureSession: sessions, SyntheticLocalPrincipal: true},
	})
	call.Route.Selector = kind + ":" + model
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	stream, err := executor.Execute(ctx, &call)
	if stream != nil {
		if probe.RequestCount() == 0 {
			_, err = stream.Recv(ctx)
		}
		if closeErr := stream.Close(); closeErr != nil {
			t.Fatalf("close stream: %v", closeErr)
		}
	}
	switch hits := probe.RequestCount(); hits {
	case 0:
		reason := corpusRefusalReason(err)
		if reason == "" {
			t.Fatalf("no request and no named capability or projection refusal (got %T): %v", err, err)
		}
		t.Logf("typed refusal: %s", reason)
	case 1:
		captured := probe.LastRequest()
		if captured.Method != http.MethodPost || !json.Valid(captured.Body) {
			t.Fatalf("invalid serialized request: %s %s", captured.Method, captured.Body)
		}
	default:
		t.Fatalf("encoder sent %d requests, want one", hits)
	}
}

func corpusRefusalReason(err error) string {
	var capability *aipapi.RejectError
	var transport *aipapi.TransportRejectError
	var requirements *aipapi.RequirementsRejectError
	var projection *aipapi.ProjectionError
	switch {
	case errors.As(err, &capability) && capability.Reason != "":
		return capability.Reason
	case capability != nil && len(capability.Missing) != 0:
		return fmt.Sprintf("missing capabilities: %v", capability.Missing)
	case errors.As(err, &transport) && transport.Operation != "" && transport.Mode != "":
		return fmt.Sprintf("unsupported invocation: %s %s", transport.Operation, transport.Mode)
	case errors.As(err, &requirements) &&
		len(requirements.MissingCaps)+len(requirements.MissingDialects)+len(requirements.MissingExtensions) != 0:
		return fmt.Sprintf("missing capabilities %v, dialects %v, extensions %v",
			requirements.MissingCaps, requirements.MissingDialects, requirements.MissingExtensions)
	case errors.As(err, &projection) && projection.Reason != "":
		return fmt.Sprintf("projection %s at %s", projection.Reason, projection.Field)
	default:
		return ""
	}
}

// The Aider capture places its second system message after the last user
// message. A successful projection has to keep that directive in history.
func requireAiderDirectiveInHistory(t *testing.T, body []byte) {
	t.Helper()
	type message struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	var request struct {
		Messages []message `json:"messages"`
		Input    []message `json:"input"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatalf("could not inspect Aider's ordered messages: %v", err)
	}
	messages := request.Messages
	if messages == nil {
		messages = request.Input
	}
	wantRoles := []string{"user", "assistant", "user", "system"}
	wantText := []string{"Fixture user message 2.", "Fixture assistant message 3.", "Fixture user message 4.", "Fixture system message 5."}
	if len(messages) < len(wantRoles) {
		t.Fatalf("serialized Aider request has %d turns, want at least %d", len(messages), len(wantRoles))
	}
	for i, msg := range messages[len(messages)-len(wantRoles):] {
		if msg.Role != wantRoles[i] || !bytes.Contains(msg.Content, []byte(wantText[i])) {
			t.Fatalf("serialized Aider request changed ordered turn %d (%s): role=%q content=%s", i, wantRoles[i], msg.Role, msg.Content)
		}
	}
}
