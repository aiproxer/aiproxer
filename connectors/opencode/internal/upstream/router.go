package upstream

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/aiproxer/aiproxer/connector-support/openaicompat"
	"github.com/aiproxer/aiproxer/connectors/opencode/internal/catalog"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type Router struct {
	kind    catalog.BackendKind
	baseURL string
	apiKey  string
	hc      *http.Client
	logger  *slog.Logger
}

func NewRouter(kind catalog.BackendKind, baseURL, apiKey string, hc *http.Client) *Router {
	if hc == nil {
		hc = http.DefaultClient
	}
	return &Router{
		kind:    kind,
		baseURL: baseURL,
		apiKey:  apiKey,
		hc:      hc,
		logger:  slog.Default(),
	}
}

func (r *Router) Open(ctx context.Context, call aipapi.Call, resolved catalog.ResolvedModel) (aipapi.ManagedEventStream, error) {
	return r.OpenWithKey(ctx, call, resolved, r.apiKey)
}

// OpenWithKey opens one attempt with an explicit caller-selected credential.
// Quota-aware selection lives with the caller (per-instance credential
// coordinator); the router applies the given key to every flavor without
// caching it, so cooled or retired keys are never reused by a stale client.
func (r *Router) OpenWithKey(ctx context.Context, call aipapi.Call, resolved catalog.ResolvedModel, apiKey string) (aipapi.ManagedEventStream, error) {
	if ctx == nil {
		return nil, fmt.Errorf("opencode: %w", aipapi.ErrNilContext)
	}
	baseURL := catalog.EndpointBaseURL(resolved.Entry, r.baseURL, resolved.Flavor)
	hc := r.hc
	if liveStreamPredicate(call, resolved.Flavor) {
		hc = streamingHTTPClient(r.hc)
	}
	switch resolved.Flavor {
	case catalog.FlavorAnthropicMessages:
		return openAnthropic(ctx, hc, baseURL, apiKey, call, resolved.WireModel, r.logger)
	case catalog.FlavorGoogleGemini:
		return openGemini(ctx, hc, baseURL, apiKey, call, resolved.WireModel, r.logger)
	case catalog.FlavorOpenAIResponses:
		return r.openAIClientFor(hc, baseURL, apiKey).Open(ctx, call, resolved.WireModel, openaicompat.FlavorResponses)
	default:
		return r.openAIClientFor(hc, baseURL, apiKey).Open(ctx, call, resolved.WireModel, openaicompat.FlavorChat)
	}
}

// liveStreamPredicate reports whether flavor's own dispatch will return a
// live response body for call, which is the only case entitled to the
// Timeout-cleared clone; every other cell keeps the timed client so its
// whole-body read stays bounded. The flavors disagree on the empty and
// mixed cells, so the gate must be per flavor:
//
//   - Anthropic/Gemini (streaming in anthropic.go):
//     Delivery==Streaming || Transport==Streaming. The zero-mode call is
//     false and falls through to those flavors' unary JSON read on the
//     timed client; either field Streaming (even if the other is
//     NonStreaming) selects their live SSE body.
//   - OpenAI chat/responses (openaicompat Client.Open, the default branch
//     below): Delivery!=NonStreaming && Transport!=NonStreaming, mirrored
//     exactly. The zero-mode call is true and streams live, so it needs
//     the clone; a contradictory pair (one field NonStreaming) is false
//     and its unary whole-body read stays on the timed client.
func liveStreamPredicate(call aipapi.Call, flavor catalog.Flavor) bool {
	switch flavor {
	case catalog.FlavorAnthropicMessages, catalog.FlavorGoogleGemini:
		return streaming(call)
	default:
		return call.Invocation.DeliveryMode != aipapi.DeliveryModeNonStreaming &&
			call.Invocation.TransportMode != aipapi.TransportModeNonStreaming
	}
}

// streamingHTTPClient returns a shallow copy of client with Timeout cleared:
// http.Client.Timeout bounds the whole exchange including body reads, so a
// streaming call on the timed client dies mid-stream once the timeout
// elapses even while events keep arriving. The copy shares the caller's
// Transport, Jar, and CheckRedirect unchanged, and the caller-owned client
// is never mutated, so non-streaming calls and catalog discovery keep their
// whole-body timeout. Nil and already-zero-timeout clients pass through.
func streamingHTTPClient(client *http.Client) *http.Client {
	if client == nil || client.Timeout == 0 {
		return client
	}
	clone := *client
	clone.Timeout = 0
	return &clone
}

func (r *Router) openAIClientFor(hc *http.Client, baseURL, apiKey string) *openaicompat.Client {
	return &openaicompat.Client{
		BaseURL:    baseURL,
		APIKey:     apiKey,
		HTTPClient: hc,
		Transport:  openaicompat.TransportChatAndResponses,
		Hooks: openaicompat.RequestHooks{
			PrepareHeaders: func(h http.Header, call aipapi.Call, model string, flavor openaicompat.Flavor) {
				if sid := resolveSessionID(call); sid != "" {
					h.Set(HeaderOpenCodeSession, sid)
				}
			},
			MutateBody: func(body map[string]any, call aipapi.Call, model string, flavor openaicompat.Flavor) error {
				sanitizeOpenAIPayload(body, model)
				return nil
			},
		},
	}
}
