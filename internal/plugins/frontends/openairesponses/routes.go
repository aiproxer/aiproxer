package openairesponses

import (
	"net/http"

	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
)

const (
	RouteOperationCreate = "openai_responses_create"
	RouteOperationCancel = "openai_responses_cancel"
)

// RouteClaims describes the routes owned by this frontend instance.
func RouteClaims(ownerID string) ([]httpcontract.RouteClaim, error) {
	claims, err := httpcontract.ClaimsForBasePath(ownerID, "/v1",
		httpcontract.RouteClaim{Method: http.MethodPost, Path: "/responses", Kind: RouteOperationCreate},
		httpcontract.RouteClaim{Method: http.MethodPost, Path: "/responses/{id}/cancel", Kind: RouteOperationCancel},
	)
	if err != nil {
		return nil, err
	}
	// Mount registers the create path methodlessly for protocol-shaped errors.
	for i := range claims {
		switch claims[i].Kind {
		case RouteOperationCreate:
			claims[i].ServePattern = claims[i].Path
		case RouteOperationCancel:
			claims[i].ServePattern = claims[i].Method + " " + claims[i].Path
		}
	}
	return claims, nil
}
