package openailegacy

import (
	"net/http"

	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
)

// RouteClaims describes the route Mount registers for one frontend owner.
func RouteClaims(ownerID string) ([]httpcontract.RouteClaim, error) {
	claims, err := httpcontract.ClaimsForBasePath(ownerID, "/v1",
		httpcontract.RouteClaim{Method: http.MethodPost, Path: "/chat/completions", Kind: "openai_chat_completions"},
	)
	if err != nil {
		return nil, err
	}
	for i := range claims {
		claims[i].ServePattern = claims[i].Path
	}
	return claims, nil
}
