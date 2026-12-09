package openailegacy

import (
	"encoding/json"
	"slices"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func (h *Handler) prefixCodec() *frontendpipe.PrefixCodec {
	if h.PrefixReuse.Store == nil {
		return nil
	}
	known := make([]string, 0, len(legacyKnownBodyKeys))
	for name := range legacyKnownBodyKeys {
		known = append(known, name)
	}
	slices.Sort(known)
	return &frontendpipe.PrefixCodec{
		KnownFields: known,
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
			opts := DecodeOptions{RouteSelector: ctx.RouteSelector, Headers: ctx.Headers, HTTPHeaders: h.HTTPHeaders, AllowBodySessionMetadata: h.Config.AllowBodySessionMetadata, singleChoiceOnly: true}
			opts.historySpan, opts.historyItems = ctx.HistoryLayout()
			decoded, items, err := decodeChatRequest(ctx.Body, opts, &prefix, ctx.ValidToolCarrier)
			if err != nil {
				return nil, nil, err
			}
			out := &frontendpipe.Decoded{DirectiveSourceMappingComplete: decoded.DirectiveSourceMappingComplete, Call: decoded.Call, Stream: decoded.Stream, RouteSelector: ctx.RouteSelector}
			if h.Config.NativeSessionHints {
				out.NativeSessionHint = sessionwire.PromptCacheKeyHint(ctx.Ctx, ctx.Body)
			}
			return out, items, nil
		},
	}
}
