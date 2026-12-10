package archtest

import "testing"

func TestJSONCodecRemainsPublicLeaf(t *testing.T) {
	t.Parallel()
	assertDepsExcludeForbidden(t, []string{"./pkg/jsoncodec"}, []forbiddenDep{
		{Substr: "github.com/aiproxer/aiproxer/internal/", ErrMsg: "public JSON codec must not import internal implementation packages"},
		{Substr: "github.com/aiproxer/aiproxer/pkg/aip", ErrMsg: "JSON codec must remain below canonical contracts, SDK, and composition"},
		{Substr: "github.com/aiproxer/aiproxer/connectors/", ErrMsg: "JSON codec must not depend on optional connectors"},
		{Substr: "github.com/aiproxer/aiproxer/connector-support/", ErrMsg: "JSON codec must not depend on optional connector support"},
		{Substr: "github.com/aiproxer/aiproxer/enterprise/", ErrMsg: "public JSON codec must not depend on Enterprise"},
	})
}
