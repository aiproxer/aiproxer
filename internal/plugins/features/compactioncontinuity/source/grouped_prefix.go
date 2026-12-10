package source

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// A predecessor watermark can name original messages rather than their marked
// expansion. Only an exact inverse-restored prefix proves that index domain.
func restoredWatermarkPrefix(call aipapi.Call, previous HighWatermark) ([]aipapi.Item, hash.Hash, error) {
	marked := false
	for _, item := range call.Items {
		marked = marked || item.MessageEnvelope != nil
		if item.ToolCall != nil && item.ToolCall.CustomTool && item.ToolCall.CustomArgumentJSON == "" {
			return nil, nil, nil
		}
		if result := item.ToolResult; result != nil && (result.CustomOutput != nil || result.CustomOutputBlob != nil) {
			return nil, nil, nil
		}
	}
	if !marked {
		return nil, nil, nil
	}
	target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(), aipapi.ReasoningReplaySupport{})
	view, err := aipapi.ProjectItemsToLegacyView(call, target)
	if err != nil {
		return nil, nil, nil
	}
	items := aipapi.NormalizedItems(aipapi.Call{Instructions: view.Instructions, Messages: view.Messages})
	if previous.ItemCount <= 0 || previous.ItemCount > len(items) {
		return nil, nil, nil
	}
	h := sha256.New()
	if err := appendItemsDigest(h, items[:previous.ItemCount]); err != nil {
		return nil, nil, err
	}
	if hex.EncodeToString(h.Sum(nil)) != previous.Digest {
		return nil, nil, nil
	}
	return items, h, nil
}
