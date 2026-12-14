package jsonshape_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/toolcallrepair/repair/jsonshape"
)

func TestToolProfiles(t *testing.T) {
	t.Parallel()
	schema := jsonshape.ToolSchemaLimits()
	if schema.MaxBytes != 256<<10 || schema.MaxDepth != 32 || !schema.RejectDuplicateNames {
		t.Fatalf("unexpected schema limits: %+v", schema)
	}

	args := jsonshape.ToolArgumentsLimits()
	if args.MaxBytes != 64<<10 || args.MaxDepth != 64 || !args.RejectDuplicateNames {
		t.Fatalf("unexpected args limits: %+v", args)
	}

	norm := jsonshape.NormalizeWithDefaults(jsonshape.Limits{MaxBytes: 100}, args)
	if norm.MaxBytes != 100 || norm.MaxDepth != args.MaxDepth {
		t.Fatalf("unexpected normalized limits: %+v", norm)
	}
}
