package anthropicmessages

import (
	"encoding/json"

	"github.com/anthropics/anthropic-sdk-go"
)

// renewalSnapshotFromParams captures the same typed request used for streaming.
// A failed capture has no raw body and is ineligible for renewal.
func renewalSnapshotFromParams(p anthropic.MessageNewParams) RenewalSnapshot {
	body, err := json.Marshal(p)
	if err != nil {
		return RenewalSnapshot{}
	}
	return RenewalSnapshot{Model: string(p.Model), RawRequest: body}
}
