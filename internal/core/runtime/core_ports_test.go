package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type corePortsReader struct{ conversationprojection.Reader }

func TestCorePorts_OverlayPreservesPresenceAndReaderProvenance(t *testing.T) {
	reader := &corePortsReader{}
	base := CorePorts{ConversationViewReader: reader, ConversationReaderStockOrigin: true}
	var boxedNil *corePortsReader
	merged := base.Overlay(CorePorts{ConversationViewReader: boxedNil})
	if merged.ConversationViewReader != boxedNil || merged.ConversationReaderStockOrigin {
		t.Fatal("boxed nil must replace the reader and clear its stock provenance")
	}
	if empty := base.Overlay(CorePorts{}); empty.ConversationViewReader != reader || !empty.ConversationReaderStockOrigin {
		t.Fatal("absent overlay must retain the reader and provenance")
	}
	if base.ConversationViewReader != reader || !base.ConversationReaderStockOrigin {
		t.Fatal("overlay mutated its input")
	}
	called := false
	bootstrap := ConversationBootstrap(func(context.Context, string, *aipapi.Call, func() (InitialModelIntent, error)) (string, error) {
		called = true
		return "", nil
	})
	if cause, err := (CorePorts{}).Overlay(CorePorts{ConversationBootstrap: bootstrap}).ConversationBootstrap(t.Context(), "a", nil, nil); err != nil || !called || cause != "" {
		t.Fatal("supplied callback was not retained")
	}
}
