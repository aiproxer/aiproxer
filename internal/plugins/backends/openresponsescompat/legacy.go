package openresponsescompat

import (
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// requireItemAuthority rejects calls without item authority.
// checkRequirements and the request builder own downstream admission.
func requireItemAuthority(id string, call aipapi.Call) error {
	if !call.HasItemAuthority() {
		return fmt.Errorf("%s: %w", id, &aipapi.ValidationError{Field: "Messages", Message: "at least one message is required"})
	}
	return nil
}
