//go:build !jsoncodec_stdlib

package jsoncodec_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/stretchr/testify/require"
)

type eligiblePlain struct {
	Name string `json:"name"`
}

type eligibleCustom struct {
	Name string `json:"name"`
}

func (c *eligibleCustom) UnmarshalJSON([]byte) error { return nil }

type eligibleStringTag struct {
	Count int `json:"count,string"`
}

func TestEligible(t *testing.T) {
	t.Parallel()
	require.True(t, jsoncodec.Eligible(&eligiblePlain{}))
	require.False(t, jsoncodec.Eligible(&eligibleCustom{}), "custom UnmarshalJSON must lose fast-path eligibility")
	require.False(t, jsoncodec.Eligible(&eligibleStringTag{}), `",string" fields must lose fast-path eligibility`)
	require.False(t, jsoncodec.Eligible(nil))
	require.False(t, jsoncodec.Eligible(eligiblePlain{}), "non-pointer destination must be ineligible")
}
