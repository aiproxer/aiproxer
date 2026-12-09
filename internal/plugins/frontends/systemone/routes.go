package systemone

import (
	"net/http"

	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
)

// RouteClaims declares this frontend's sole non-streaming create route.
func RouteClaims(ownerID string) ([]httpcontract.RouteClaim, error) {
	claims, err := httpcontract.ClaimsForBasePath(ownerID, "/v1", httpcontract.RouteClaim{Method: http.MethodPost, Path: "/systemone", Kind: "systemone_decision"})
	if err != nil {
		return nil, err
	}
	for i := range claims {
		claims[i].ServePattern = claims[i].Path
	}
	return claims, nil
}
