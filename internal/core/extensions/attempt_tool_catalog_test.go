package extensions_test

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestEffectiveToolCatalogFromContext_DistinguishesAbsentFromEmpty(t *testing.T) {
	t.Parallel()

	if catalog, known := extensions.EffectiveToolCatalogFromContext(context.Background()); catalog != nil || known {
		t.Fatalf("unattached context = (%v, %v), want (nil, false)", catalog, known)
	}

	attachedNil := extensions.WithEffectiveToolCatalog(context.Background(), nil)
	if catalog, known := extensions.EffectiveToolCatalogFromContext(attachedNil); catalog != nil || !known {
		t.Fatalf("attached nil catalog = (%v, %v), want (nil, true)", catalog, known)
	}

	attachedEmpty := extensions.WithEffectiveToolCatalog(context.Background(), []aipapi.ToolDef{})
	if catalog, known := extensions.EffectiveToolCatalogFromContext(attachedEmpty); len(catalog) != 0 || !known {
		t.Fatalf("attached empty catalog = (%v, %v), want (empty, true)", catalog, known)
	}

	tools := []aipapi.ToolDef{{Name: "read_file"}}
	attached := extensions.WithEffectiveToolCatalog(context.Background(), tools)
	catalog, known := extensions.EffectiveToolCatalogFromContext(attached)
	if !known || len(catalog) != 1 || catalog[0].Name != "read_file" {
		t.Fatalf("attached catalog = (%v, %v), want ([read_file], true)", catalog, known)
	}
}
