package acp

import "github.com/aiproxer/aiproxer/pkg/jsoncodec"

type rpcRequest struct {
	JSONRPC string               `json:"jsonrpc"`
	ID      jsoncodec.RawMessage `json:"id,omitempty"`
	Method  string               `json:"method"`
	Params  jsoncodec.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string               `json:"jsonrpc"`
	ID      jsoncodec.RawMessage `json:"id"`
	Result  jsoncodec.RawMessage `json:"result"`
	Error   *rpcErrorBody        `json:"error"`
}

type rpcErrorBody struct {
	Code    int                  `json:"code"`
	Message string               `json:"message"`
	Data    jsoncodec.RawMessage `json:"data"`
}
