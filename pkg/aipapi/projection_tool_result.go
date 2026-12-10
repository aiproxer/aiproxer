package aipapi

import (
	"fmt"
	"io"
	"math"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func toolResultFromLegacyPart(p Part) (*ToolResultItem, error) {
	result := &ToolResultItem{CallID: p.ToolCallID, Name: p.ToolName}
	if p.CustomTool {
		result.CustomOutput = append(jsoncodec.RawMessage(nil), p.Content...)
		result.CustomOutputBlob = p.ContentBlob
		result.ProviderItemID = p.ProviderToolItemID
	} else if p.TextLen() > 0 {
		result.Output, result.OutputBlob = p.Text, p.TextBlob
	} else {
		output, blob, err := rawToolResultOutput(p.Content, p.ContentBlob)
		if err != nil {
			return nil, err
		}
		result.Output, result.OutputBlob = output, blob
		result.RawOutput = p.Content != nil || p.ContentBlob != nil
	}
	return result, nil
}

func rawToolResultOutput(content jsoncodec.RawMessage, blob *ContentBlob) (string, *ContentBlob, error) {
	if blob == nil {
		return string(content), nil, nil
	}
	r, err := blob.Open()
	if err != nil {
		return "", nil, fmt.Errorf("Part.Content: %w", err)
	}
	var input io.Reader = r
	if blob.Len() < math.MaxInt64 {
		input = io.LimitReader(r, blob.Len()+1)
	}
	buffer := make([]byte, 32<<10)
	total, readErr := io.CopyBuffer(io.Discard, input, buffer)
	closeErr := r.Close()
	if readErr != nil || closeErr != nil || total != blob.Len() {
		return "", nil, fmt.Errorf("Part.Content: %w", ErrContentBlobRead)
	}
	return "", blob, nil
}
