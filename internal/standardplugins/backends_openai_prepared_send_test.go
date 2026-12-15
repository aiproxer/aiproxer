package standardplugins

// BF403P — the shipped openai-legacy factory carries one typed prepared-send
// economic profile from the public billing-construction carrier onto the
// adapter's own frozen profile, bounded to the exact configured instance and
// route model. Every other configuration stays inert: no attachment, another
// instance, an uncovered model, an unrelated family and a YAML key all leave
// the legacy constructor and its version-0 declaration unchanged.
//
// A syntactically valid material digest is explicitly NOT sufficient evidence:
// the owner re-reads the admitted material and refuses a mismatch, so this file
// proves the factory publishes the contract and that the adapter refuses a
// route the attachment does not cover, before any inference.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/identity"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"gopkg.in/yaml.v3"
)

const (
	bf403pInstance   = "openai-legacy"
	bf403pModel      = "gpt-4o-mini"
	bf403pOtherModel = "gpt-4o"
	bf403pProfileID  = "openai.chat.text.fs1"
	// bf403pMaterialID is a syntactically valid lowercase digest. It proves the
	// carrier's shape only; the durable owner still decides whether it names
	// the admitted material.
	bf403pMaterialID = "2f8c1d0e9b7a64530fedcba98765432100ffeeddccbbaa998877665544332211"
	bf403pInputBound = int64(4096)
	bf403pCatBound   = int64(8000)
)

// bf403pProfile is the one complete attachment the supported profile needs.
func bf403pProfile() *sdkbilling.PreparedSendProfile {
	return &sdkbilling.PreparedSendProfile{
		BackendInstance:           bf403pInstance,
		Model:                     bf403pModel,
		MaterialID:                bf403pMaterialID,
		EconomicProfileID:         bf403pProfileID,
		InputCeilingSource:        "provider_context_ceiling",
		InputCeilingTokens:        bf403pInputBound,
		CatalogOutputTokens:       bf403pCatBound,
		AllowClientOutputFallback: true,
		OutputIncludesReasoning:   true,
		OutputCapEnforced:         true,
	}
}

// bf403pBackendYAML is the configured backend row: a static model inventory, no
// credential and no secrets.
func bf403pBackendYAML(t *testing.T, baseURL string) yaml.Node {
	t.Helper()
	raw := "base_url: " + baseURL + "\n" +
		"models:\n  source: inline\n  items:\n" +
		"    - canonical_id: openai/" + bf403pModel + "\n      native_id: " + bf403pModel + "\n      display_name: GPT-4o mini\n" +
		"    - canonical_id: openai/" + bf403pOtherModel + "\n      native_id: " + bf403pOtherModel + "\n      display_name: GPT-4o\n"
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &node); err != nil {
		t.Fatalf("backend yaml: %v", err)
	}
	return node
}

// bf403pBuildWithAttachment builds the row exactly as the generation assembly
// does: the installed essential table, the neutral dependency value carrying the
// attachment, and the real hosted keys.
func bf403pBuildWithAttachment(t *testing.T, node yaml.Node, profile *sdkbilling.PreparedSendProfile) execbackend.Backend {
	t.Helper()
	reg := pluginreg.NewRegistry()
	if err := InstallStandardBackendsOn(reg, UpstreamAPIKeys{OpenAI: []string{bf403pTestKey}}); err != nil {
		t.Fatalf("install the essential backend table: %v", err)
	}
	be, err := reg.BuildBackend(openailegacyFactoryKind, node, nil, pluginreg.BackendFactoryDeps{
		Identity: identity.Config{}, PreparedSendProfile: profile,
	})
	if err != nil {
		t.Fatalf("build the openai-legacy row: %v", err)
	}
	return be
}

// bf403pTestKey is the repository's approved synthetic host credential. The
// adapter requires a resolved key to construct a real pool; the value is never
// a provider secret and never leaves the deterministic local upstream.
const bf403pTestKey = testkit.SyntheticOpenAIAPIKey

// openailegacyFactoryKind is the installed factory identity of the adapter this
// proof configures.
const openailegacyFactoryKind = "openai-legacy"

func TestFinancialSafetyBF403PAttachment(t *testing.T) {
	t.Run("attachment_publishes_the_prepared_send_contract", func(t *testing.T) {
		be := bf403pBuildWithAttachment(t, bf403pBackendYAML(t, "https://example.invalid/v1"), bf403pProfile())
		if be.PreparedSendAccountingVersion != execbackend.PreparedSendAccountingVersionV1 {
			t.Fatalf("prepared-send accounting version = %d, want %d from the attached profile",
				be.PreparedSendAccountingVersion, execbackend.PreparedSendAccountingVersionV1)
		}
	})

	t.Run("absent_attachment_keeps_the_legacy_constructor", func(t *testing.T) {
		be := bf403pBuildWithAttachment(t, bf403pBackendYAML(t, "https://example.invalid/v1"), nil)
		if be.PreparedSendAccountingVersion != 0 {
			t.Fatalf("prepared-send accounting version = %d, want the legacy 0 without an attachment",
				be.PreparedSendAccountingVersion)
		}
	})

	t.Run("yaml_carries_no_switch", func(t *testing.T) {
		// The same backend row, plus a YAML block shaped like the attachment.
		// YAML cannot opt in: only the typed binding field can.
		raw := "base_url: https://example.invalid/v1\n" +
			"financial_profile:\n  id: " + bf403pProfileID + "\n  material_id: " + bf403pMaterialID + "\n" +
			"models:\n  source: inline\n  items:\n    - canonical_id: openai/" + bf403pModel + "\n      native_id: " + bf403pModel + "\n      display_name: GPT-4o mini\n"
		var node yaml.Node
		if err := yaml.Unmarshal([]byte(raw), &node); err != nil {
			t.Fatalf("backend yaml: %v", err)
		}
		be := bf403pBuildWithAttachment(t, node, nil)
		if be.PreparedSendAccountingVersion != 0 {
			t.Fatalf("prepared-send accounting version = %d, want 0: no YAML key may opt in",
				be.PreparedSendAccountingVersion)
		}
	})

	t.Run("unrelated_family_stays_inert", func(t *testing.T) {
		// The attachment names openai-legacy. A different essential family built
		// under the same dependency value must not publish the contract.
		reg := pluginreg.NewRegistry()
		if err := InstallStandardBackendsOn(reg, UpstreamAPIKeys{}); err != nil {
			t.Fatalf("install the essential backend table: %v", err)
		}
		var node yaml.Node
		if err := yaml.Unmarshal([]byte("models:\n  source: inline\n  items:\n    - canonical_id: anthropic/claude\n      native_id: claude\n      display_name: Claude\n"), &node); err != nil {
			t.Fatalf("backend yaml: %v", err)
		}
		be, err := reg.BuildBackend("anthropic", node, nil, pluginreg.BackendFactoryDeps{
			Identity: identity.Config{}, PreparedSendProfile: bf403pProfile(),
		})
		if err != nil {
			t.Fatalf("build the anthropic row: %v", err)
		}
		if be.PreparedSendAccountingVersion != 0 {
			t.Fatalf("prepared-send accounting version = %d, want 0 for an unrelated family",
				be.PreparedSendAccountingVersion)
		}
	})

	t.Run("uncovered_model_sends_nothing", func(t *testing.T) {
		// The attachment covers gpt-4o-mini; the request names gpt-4o. A real
		// prepared-send owner is attached, so a bypass would both authorize a
		// send and reach the provider. The adapter must refuse on its own model
		// identity before either: zero owner prepares and zero inference.
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-bf403p","object":"chat.completion","created":1700000000,` +
				`"model":"` + bf403pOtherModel + `","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},` +
				`"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		}))
		t.Cleanup(server.Close)

		reg := pluginreg.NewRegistry()
		if err := InstallStandardBackendsOn(reg, UpstreamAPIKeys{OpenAI: []string{bf403pTestKey}}); err != nil {
			t.Fatalf("install the essential backend table: %v", err)
		}
		be, err := reg.BuildBackend(openailegacyFactoryKind, bf403pBackendYAML(t, server.URL+"/v1"), server.Client(), pluginreg.BackendFactoryDeps{
			Identity: identity.Config{}, PreparedSendProfile: bf403pProfile(),
		})
		if err != nil {
			t.Fatalf("build the openai-legacy row: %v", err)
		}
		if be.PreparedSendAccountingVersion != execbackend.PreparedSendAccountingVersionV1 {
			t.Fatalf("prepared-send accounting version = %d, want the attached profile published",
				be.PreparedSendAccountingVersion)
		}
		owner := &bf403pOwner{}
		err = bf403pOpen(be, owner, bf403pOtherModel)
		if err == nil {
			t.Fatal("an uncovered model must be refused before authorization and inference")
		}
		if !errors.Is(err, sdkbilling.ErrPreparedSendRefused) {
			t.Fatalf("refusal = %v, want the prepared-send refusal identity", err)
		}
		if prepares := owner.prepares.Load(); prepares != 0 {
			t.Fatalf("prepared-send authorizations = %d, want 0 for a model the attachment does not cover", prepares)
		}
		if got := requests.Load(); got != 0 {
			t.Fatalf("upstream inference requests = %d, want 0 for a model the attachment does not cover", got)
		}
	})

	t.Run("refusing_owner_stops_the_send", func(t *testing.T) {
		// The owner is the accounting authority. When it refuses — the shape a
		// mismatched material, an uncovered frozen offer or a missing admission
		// produces — the adapter must make zero inference requests. A
		// digest-valid attachment therefore never authorizes a send by itself.
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-bf403p","object":"chat.completion","created":1700000000,` +
				`"model":"` + bf403pModel + `","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},` +
				`"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		}))
		t.Cleanup(server.Close)

		reg := pluginreg.NewRegistry()
		if err := InstallStandardBackendsOn(reg, UpstreamAPIKeys{OpenAI: []string{bf403pTestKey}}); err != nil {
			t.Fatalf("install the essential backend table: %v", err)
		}
		be, err := reg.BuildBackend(openailegacyFactoryKind, bf403pBackendYAML(t, server.URL+"/v1"), server.Client(), pluginreg.BackendFactoryDeps{
			Identity: identity.Config{}, PreparedSendProfile: bf403pProfile(),
		})
		if err != nil {
			t.Fatalf("build the openai-legacy row: %v", err)
		}
		err = bf403pOpen(be, &bf403pRefusingOwner{}, bf403pModel)
		if err == nil {
			t.Fatal("a refusing owner must stop the send")
		}
		if !errors.Is(err, sdkbilling.ErrPreparedSendRefused) {
			t.Fatalf("refusal = %v, want the prepared-send refusal identity", err)
		}
		if got := requests.Load(); got != 0 {
			t.Fatalf("upstream inference requests = %d, want 0 after an owner refusal", got)
		}
	})

	t.Run("covered_model_reaches_the_owner_once", func(t *testing.T) {
		// The same rig with the *covered* model: exactly one authorization and
		// exactly one inference, which is what makes the zero above a fact
		// about the refusal rather than a dead rig.
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-bf403p","object":"chat.completion","created":1700000000,` +
				`"model":"` + bf403pModel + `","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},` +
				`"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		}))
		t.Cleanup(server.Close)

		reg := pluginreg.NewRegistry()
		if err := InstallStandardBackendsOn(reg, UpstreamAPIKeys{OpenAI: []string{bf403pTestKey}}); err != nil {
			t.Fatalf("install the essential backend table: %v", err)
		}
		be, err := reg.BuildBackend(openailegacyFactoryKind, bf403pBackendYAML(t, server.URL+"/v1"), server.Client(), pluginreg.BackendFactoryDeps{
			Identity: identity.Config{}, PreparedSendProfile: bf403pProfile(),
		})
		if err != nil {
			t.Fatalf("build the openai-legacy row: %v", err)
		}
		owner := &bf403pOwner{}
		if err := bf403pOpen(be, owner, bf403pModel); err != nil {
			t.Fatalf("covered route err=%v, want one authorized send", err)
		}
		if prepares := owner.prepares.Load(); prepares != 1 {
			t.Fatalf("prepared-send authorizations = %d, want exactly one", prepares)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("upstream inference requests = %d, want exactly one", got)
		}
	})

	t.Run("native_model_is_the_compared_identity", func(t *testing.T) {
		// A configured alias makes the canonical route id differ from the native
		// wire id: Primary.Model is "gpt-4o-mini-alias", Primary.NativeModel is
		// "gpt-4o-mini". The runtime projects the candidate with
		// routing.BackendFacingCandidate before Open, so the adapter's final
		// params.Model is the NATIVE id. This row pins both halves of that
		// contract:
		//
		//   * an attachment naming the native id covers the attempt, and
		//   * an attachment naming the canonical alias does NOT, because an
		//     alias is a separate identity the attachment never infers.
		const (
			canonicalAlias = "gpt-4o-mini-alias"
			nativeWireID   = bf403pModel
		)
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-bf403p","object":"chat.completion","created":1700000000,` +
				`"model":"` + nativeWireID + `","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},` +
				`"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		}))
		t.Cleanup(server.Close)

		build := func(profile *sdkbilling.PreparedSendProfile) execbackend.Backend {
			t.Helper()
			reg := pluginreg.NewRegistry()
			if err := InstallStandardBackendsOn(reg, UpstreamAPIKeys{OpenAI: []string{bf403pTestKey}}); err != nil {
				t.Fatalf("install the essential backend table: %v", err)
			}
			be, err := reg.BuildBackend(openailegacyFactoryKind, bf403pBackendYAML(t, server.URL+"/v1"), server.Client(), pluginreg.BackendFactoryDeps{
				Identity: identity.Config{}, PreparedSendProfile: profile,
			})
			if err != nil {
				t.Fatalf("build the openai-legacy row: %v", err)
			}
			return be
		}

		// The aliased attempt exactly as the runtime presents it to the adapter.
		aliased := routing.BackendFacingCandidate(routing.AttemptCandidate{Primary: routing.Primary{
			Backend: openailegacyFactoryKind, Model: canonicalAlias, NativeModel: nativeWireID,
		}})
		if aliased.Primary.Model != nativeWireID {
			t.Fatalf("backend-facing model = %q, want the native wire id %q", aliased.Primary.Model, nativeWireID)
		}

		// (1) The native identity is covered: one authorization, one inference.
		nativeOwner := &bf403pOwner{}
		if err := bf403pOpenCandidate(build(bf403pProfile()), nativeOwner, aliased); err != nil {
			t.Fatalf("native-id attachment over an aliased route err=%v, want one authorized send", err)
		}
		if got := nativeOwner.prepares.Load(); got != 1 {
			t.Fatalf("prepared-send authorizations = %d, want exactly one for the covered native id", got)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("upstream inference requests = %d, want exactly one", got)
		}

		// (2) The canonical alias is a different identity and must not be
		// accepted: zero authorizations, zero inference.
		aliasProfile := bf403pProfile()
		aliasProfile.Model = canonicalAlias
		aliasOwner := &bf403pOwner{}
		err := bf403pOpenCandidate(build(aliasProfile), aliasOwner, aliased)
		if err == nil {
			t.Fatal("an attachment naming the canonical alias must not authorize the native route")
		}
		if !errors.Is(err, sdkbilling.ErrPreparedSendRefused) {
			t.Fatalf("refusal = %v, want the prepared-send refusal identity", err)
		}
		if got := aliasOwner.prepares.Load(); got != 0 {
			t.Fatalf("prepared-send authorizations = %d, want 0 for an alias identity", got)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("upstream inference requests = %d, want the count unchanged at 1", got)
		}
	})
}

// bf403pOwner is a deterministic prepared-send owner that authorizes every send
// it is asked about and records the count. It evaluates no money.
type bf403pOwner struct {
	mu       sync.Mutex
	prepares atomic.Int64
}

func (o *bf403pOwner) PrepareSend(_ context.Context, in sdkbilling.PreparedSendInput) (sdkbilling.PreparedSendReceipt, error) {
	o.prepares.Add(1)
	o.mu.Lock()
	defer o.mu.Unlock()
	return sdkbilling.PreparedSendReceipt{
		StoreID: "store-bf403p", AccountID: "acct-bf403p", CallID: "call-bf403p",
		BLegID: "bleg-bf403p", SendOrdinal: 1, RequestDigest: in.RequestDigest, Token: "bf403p-token",
	}, nil
}

func (o *bf403pOwner) RecordSendDisposition(context.Context, sdkbilling.PreparedSendReceipt, sdkbilling.PreparedSendDisposition) error {
	return nil
}

// bf403pOpen executes one non-streaming chat turn for the given model under the
// supplied owner and returns the terminal error.
func bf403pOpen(be execbackend.Backend, owner sdkbilling.PreparedSendControl, model string) error {
	if be.Open == nil {
		return errors.New("the built backend has no Open function")
	}
	capTokens := 64
	call := aipapi.Call{
		ID:         "bf403p-uncovered",
		Route:      aipapi.RouteIntent{Selector: openailegacyFactoryKind + ":" + model},
		Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "uncovered route"}}}},
		Options:    aipapi.GenerationOptions{MaxOutputTokens: &capTokens},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions, TransportMode: aipapi.TransportModeNonStreaming},
	}
	ctx := sdkbilling.WithPreparedSendControl(context.Background(), owner)
	stream, err := be.Open(ctx, call, routing.AttemptCandidate{Primary: routing.Primary{Backend: openailegacyFactoryKind, Model: model}})
	if err != nil {
		return err
	}
	if stream != nil {
		_ = stream.Close()
	}
	return nil
}

// bf403pOpenCandidate executes one non-streaming chat turn for an exact
// candidate (already projected by the runtime's BackendFacingCandidate) under
// the supplied owner and returns the terminal error.
func bf403pOpenCandidate(be execbackend.Backend, owner sdkbilling.PreparedSendControl, cand routing.AttemptCandidate) error {
	if be.Open == nil {
		return errors.New("the built backend has no Open function")
	}
	capTokens := 64
	call := aipapi.Call{
		ID:         "bf403p-candidate",
		Route:      aipapi.RouteIntent{Selector: openailegacyFactoryKind + ":" + cand.Primary.Model},
		Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "candidate probe"}}}},
		Options:    aipapi.GenerationOptions{MaxOutputTokens: &capTokens},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions, TransportMode: aipapi.TransportModeNonStreaming},
	}
	ctx := sdkbilling.WithPreparedSendControl(context.Background(), owner)
	stream, err := be.Open(ctx, call, cand)
	if err != nil {
		return err
	}
	if stream != nil {
		_ = stream.Close()
	}
	return nil
}

// bf403pRefusingOwner is the deterministic owner that refuses every send. It is
// the shape a mismatched frozen material produces at the Enterprise owner.
type bf403pRefusingOwner struct{}

func (*bf403pRefusingOwner) PrepareSend(context.Context, sdkbilling.PreparedSendInput) (sdkbilling.PreparedSendReceipt, error) {
	return sdkbilling.PreparedSendReceipt{}, sdkbilling.ErrPreparedSendRefused
}

func (*bf403pRefusingOwner) RecordSendDisposition(context.Context, sdkbilling.PreparedSendReceipt, sdkbilling.PreparedSendDisposition) error {
	return sdkbilling.ErrPreparedSendRefused
}
