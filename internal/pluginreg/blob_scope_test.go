package pluginreg

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcatalog"
)

type blobAwareTransform struct{}

func (blobAwareTransform) ID() string                        { return "blob-aware" }
func (blobAwareTransform) Order() int                        { return 0 }
func (blobAwareTransform) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailOpen }
func (blobAwareTransform) AcceptsContentBlobs() bool         { return true }
func (blobAwareTransform) Handle(context.Context, *aipapi.Call, request.RequestMeta, request.Services) error {
	return nil
}

type blobAwareFilter struct{}

func (blobAwareFilter) ID() string                        { return "blob-aware" }
func (blobAwareFilter) Order() int                        { return 0 }
func (blobAwareFilter) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailOpen }
func (blobAwareFilter) AcceptsContentBlobs() bool         { return true }
func (blobAwareFilter) Handle(context.Context, *aipapi.Call, toolcatalog.CatalogMeta, toolcatalog.Services) error {
	return nil
}

type inlineTransform struct{}

func (inlineTransform) ID() string                        { return "inline" }
func (inlineTransform) Order() int                        { return 0 }
func (inlineTransform) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailOpen }
func (inlineTransform) Handle(context.Context, *aipapi.Call, request.RequestMeta, request.Services) error {
	return nil
}

func TestScopedPlanesForwardBlobCapability(t *testing.T) {
	if !sdkhooks.AcceptsContentBlobs(wrapRequestTransforms("instance", []request.Transform{blobAwareTransform{}})[0]) {
		t.Fatal("scoped request transform dropped the blob capability")
	}
	if !sdkhooks.AcceptsContentBlobs(wrapToolCatalogFilters("instance", []toolcatalog.Filter{blobAwareFilter{}})[0]) {
		t.Fatal("scoped tool catalog filter dropped the blob capability")
	}
	if sdkhooks.AcceptsContentBlobs(wrapRequestTransforms("instance", []request.Transform{inlineTransform{}})[0]) {
		t.Fatal("scoped request transform invented the blob capability")
	}
}
