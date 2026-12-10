package acp

import (
	"context"
	"fmt"
	"net/http"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func (c *client) setSessionConfigOption(ctx context.Context, sessionID, configID, value string) error {
	_, err := c.setSessionConfigOptionResult(ctx, sessionID, configID, value)
	return err
}

func (c *client) setSessionConfigOptionResult(ctx context.Context, sessionID, configID, value string) (jsoncodec.RawMessage, error) {
	id := c.rpcID()
	params := map[string]any{
		"sessionId": sessionID,
		"configId":  configID,
		"value":     value,
	}
	pb, err := jsoncodec.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("acp: session/set_config_option marshal params: %w", err)
	}
	req := rpcRequest{JSONRPC: "2.0", ID: jsonRPCNumericID(id), Method: "session/set_config_option", Params: pb}
	body, err := jsoncodec.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("acp: session/set_config_option marshal request: %w", err)
	}
	raw, err := c.t.CallUnary(ctx, body, http.StatusOK)
	if err != nil {
		return nil, fmt.Errorf("acp: session/set_config_option call: %w", err)
	}
	var res rpcResponse
	if err := jsoncodec.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("acp: session/set_config_option decode: %w", err)
	}
	if err := rpcErrFromBody("session/set_config_option", res.Error); err != nil {
		return nil, err
	}
	return res.Result, nil
}
