package openairesponses

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openaiwire"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// EncodeOptions controls wire identifiers for encoded Responses payloads.
type EncodeOptions struct {
	ResponseID               string
	MessageID                string
	CreatedAt                int64
	ExposeAipUsageExtensions bool
	// namespaceTools restores client namespace/bare-member identities for
	// model-emitted projected tool names. It is per-request state, never a
	// wire field.
	namespaceTools     *namespaceToolMapping
	previousResponseID string
	store              *bool
	continuation       *continuationTurn
	storageLog         *slog.Logger
	trackResponse      func(context.Context, wireResponse, func() []any) func()
}

func (opts EncodeOptions) finishContinuation(ctx context.Context, response *wireResponse) {
	response.PreviousResponseID = opts.previousResponseID
	response.Store = opts.store
	if opts.continuation == nil {
		return
	}
	if err := opts.continuation.finish(ctx, opts, response.Output, response.Status); err != nil {
		opts.storageLog.WarnContext(ctx, "openairesponses: response could not be retained for continuation")
	}
	response.Store = &opts.continuation.saved
}

func defaultEncodeOptions(call *aipapi.Call, opts EncodeOptions) EncodeOptions {
	if opts.ResponseID == "" {
		opts.ResponseID = "resp_" + diag.StableCallToken(call)
	}
	if opts.MessageID == "" {
		opts.MessageID = "msg_" + opts.ResponseID
	}
	if opts.CreatedAt == 0 {
		opts.CreatedAt = diag.StableUnix(call)
	}
	return opts
}

// WriteErrorJSON writes an OpenAI-shaped JSON error before any streamed bytes.
func WriteErrorJSON(w http.ResponseWriter, status int, message, errType, code string) error {
	return openaiwire.WriteErrorJSON(w, status, message, errType, code)
}
