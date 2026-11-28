package aipapi_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestGenerationOptionsJSONPreservesExplicitControls(t *testing.T) {
	options := aipapi.GenerationOptions{
		TopK:          new(int64(0)),
		StopSequences: []string{},
		Thinking:      &aipapi.ThinkingControl{Mode: aipapi.ThinkingDisabled},
	}

	encoded, err := json.Marshal(options)
	require.NoError(t, err)

	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &fields))
	require.JSONEq(t, `0`, string(fields["TopK"]))
	require.JSONEq(t, `[]`, string(fields["StopSequences"]))
	require.JSONEq(t, `{"Mode":"disabled","BudgetTokens":0,"Display":""}`, string(fields["Thinking"]))
}
