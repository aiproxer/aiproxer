package acp

import (
	"strconv"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// jsonRPCNumericID returns a JSON-RPC "id" value as a JSON number (no string quotes).
func jsonRPCNumericID(id int64) jsoncodec.RawMessage {
	return jsoncodec.RawMessage(strconv.AppendInt(nil, id, 10))
}
