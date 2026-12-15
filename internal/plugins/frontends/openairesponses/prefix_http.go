package openairesponses

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// prefixCodec binds the stock Responses HTTP create endpoint to the scoped
// prefix store. Only full-history input-array requests participate:
// continuation-only requests (previous_response_id present) decline before
// binding, and string input never reaches reuse because the capture only
// exposes array history. The native delegate and WebSocket routes never run
// this Spec decode, so they keep their original behavior.
func (h *Handler) prefixCodec() *frontendpipe.PrefixCodec {
	if h.PrefixReuse.Store == nil {
		return nil
	}
	known := make([]string, 0, len(responsesKnownBodyKeys))
	for name := range responsesKnownBodyKeys {
		known = append(known, name)
	}
	slices.Sort(known)
	return &frontendpipe.PrefixCodec{
		KnownFields:   known,
		Operation:     "responses",
		HistoryField:  "input",
		ExcludeFields: []string{"previous_response_id"},
		AcquireGate: func(session aipapi.SessionRef) bool {
			return strings.TrimSpace(session.ResumeToken) != "" || strings.TrimSpace(session.AuthoritativeSessionID) != ""
		},
		Session: func(metadata []byte, ctx frontendpipe.DecodeContext) (aipapi.SessionRef, error) {
			var ref aipapi.SessionRef
			var values map[string]string
			if len(metadata) != 0 && h.Config.AllowBodySessionMetadata {
				if err := json.Unmarshal(metadata, &values); err != nil {
					return ref, err
				}
			}
			err := sessionwire.ApplyRequestSession(&ref, ctx.Headers, h.HTTPHeaders, values, h.Config.AllowBodySessionMetadata)
			return ref, err
		},
		Decode: func(ctx frontendpipe.DecodeContext, prefix prefixreuse.VerifiedPrefix) (*frontendpipe.Decoded, []prefixreuse.DecodedItem, error) {
			storeFalseByDefault, storeTrueWithoutPrincipal := h.synthesizedStoreFalseDefaults(ctx.Ctx)
			historySpan, historyItems := ctx.HistoryLayout()
			decoded, items, err := decodeCreateRequest(ctx.Body, DecodeOptions{
				RouteSelector:             ctx.RouteSelector,
				Headers:                   ctx.Headers,
				HTTPHeaders:               h.HTTPHeaders,
				NamespaceTools:            h.Config.NamespaceTools,
				StrictTruncation:          h.Config.StrictTruncation,
				StrictStore:               h.Config.StrictStore,
				StatelessCodex:            h.Config.StatelessCodex,
				storeFalseByDefault:       storeFalseByDefault,
				storeTrueWithoutPrincipal: storeTrueWithoutPrincipal,
				AllowContinuation:         h.ContinuationStore != nil,
				AllowBodySessionMetadata:  h.Config.AllowBodySessionMetadata,
				syntaxValidated:           ctx.BodyWasValidated(),
				historySpan:               historySpan,
				historyItems:              historyItems,
			}, &prefix, ctx.ValidToolCarrier)
			if err != nil {
				return nil, nil, err
			}
			h.warnNamespaceProjection(decoded.namespaceTools)
			out := &frontendpipe.Decoded{DirectiveSourceMappingComplete: decoded.DirectiveSourceMappingComplete && decoded.previousResponseID == "", Call: decoded.Call, Stream: decoded.Stream, RouteSelector: ctx.RouteSelector, Extra: decoded}
			if h.Config.NativeSessionHints && !slices.Contains(decoded.degradations, diag.DegradedResponsesPromptCacheKey) {
				out.NativeSessionHint = sessionwire.PromptCacheKeyHint(ctx.Ctx, ctx.Body)
			}
			return out, items, nil
		},
	}
}
