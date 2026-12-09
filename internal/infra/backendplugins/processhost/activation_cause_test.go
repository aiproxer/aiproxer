package processhost_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/processhost"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/trust"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

// TestActivatePreservesDialCause pins that a failed DialAndConfigure reports the
// reason code and the connector's own cause, not the reason alone.
//
// The host classified the failure as ReasonHandshakeFailed but formatted the
// connector error with %v, so the cause left the error chain: a caller could see
// handshake_failed and could not tell a cancellation or deadline from a protocol
// mismatch without parsing the rendered message. %w keeps the reason reachable
// with errors.Is while making the cause matchable too, and renders identical
// bytes.
func TestActivatePreservesDialCause(t *testing.T) {
	t.Parallel()

	h := processhost.NewHost(processhost.Config{
		Launcher: &processhost.TestLauncher{PID: 9102},
		Channel:  &processhost.TestChannel{},
	})
	_, err := h.Activate(context.Background(), processhost.ActivateRequest{
		InstanceID: "dial-cause", Artifact: &trust.VerifiedArtifact{DigestHex: "dial-cause-aa"},
		Model: processhost.ProcessModelPerInstance,
		DialAndConfigure: func(context.Context, net.Conn, processhost.PeerIdentity, uint64, backendplugin.SecretBundle, []byte) error {
			return fmt.Errorf("connector configure: %w", context.Canceled)
		},
	})
	if err == nil {
		t.Fatal("activation of a failing connector reported success")
	}
	if !errors.Is(err, processhost.ReasonHandshakeFailed) {
		t.Errorf("activation error = %v, want the handshake reason reachable", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("activation error = %v, want the connector's cause reachable", err)
	}
}
