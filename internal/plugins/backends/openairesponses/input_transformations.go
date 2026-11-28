package openairesponses

import (
	"context"
	"log/slog"

	"github.com/openai/openai-go/v3/responses"
)

func observeInputTransformations(ctx context.Context, resp responses.Response) {
	logger := slog.Default()
	const message = "openai_responses_input_transformations"
	if !resp.JSON.InputTransformations.Valid() {
		status := "absent"
		if resp.JSON.InputTransformations.Raw() != "" {
			status = "unavailable"
		}
		logger.DebugContext(ctx, message, "status", status)
		return
	}
	if len(resp.InputTransformations) == 0 {
		logger.DebugContext(ctx, message, "status", "empty")
		return
	}

	counts := make(map[string]int)
	for _, item := range resp.InputTransformations {
		if item.Type == "reasoning" && item.Action == "removed" {
			counts[reasoningRemovalReason(item.Reason)]++
		}
	}
	if len(counts) == 0 {
		logger.DebugContext(ctx, message, "status", "no_reported_reasoning_removals")
		return
	}
	attrs := make([]slog.Attr, 0, len(counts))
	for reason, count := range counts {
		attrs = append(attrs, slog.Int(reason, count))
	}
	logger.LogAttrs(ctx, slog.LevelInfo, message, slog.String("status", "removed"), slog.GroupAttrs("counts", attrs...))
}

func reasoningRemovalReason(reason string) string {
	switch reason {
	case "prefix_mismatch", "end_user_mismatch", "model_mismatch", "organization_mismatch", "turn_boundary":
		return reason
	default:
		return "other"
	}
}
