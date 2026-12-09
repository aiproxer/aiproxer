package frontendpipe_test

import (
	"encoding/json"
	"errors"
	"math"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// First-event serialization failure must also take the explicit error path,
// without leaking the encoder's raw diagnostic. Arrival is not successful output.
func TestPumpSSE_FirstSerializationFailureIsReported(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()
	s := aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "first"}})
	err := frontendpipe.PumpSSEWithFailure(t.Context(), w, s, nil, func(aipapi.Event) (bool, error) {
		_, err := json.Marshal(math.Inf(1))
		return false, err
	}, func(err error) error {
		return json.NewEncoder(w).Encode(map[string]string{"message": execerr.ClassifyExecute(err).Message})
	})
	if err == nil || !strings.Contains(w.Body.String(), `"message":"internal error"`) {
		t.Fatalf("missing serialized error: err=%v body=%s", err, w.Body.String())
	}
}

func TestPumpSSE_CloseFailureAfterSuccessDoesNotEmitSecondTerminal(t *testing.T) {
	t.Parallel()
	closeErr := errors.New("cleanup failed")
	s := &scriptedStream{evs: []aipapi.Event{{Kind: aipapi.EventResponseFinished}}, closeErr: closeErr}
	failed := false
	err := frontendpipe.PumpSSEWithFailure(t.Context(), httptest.NewRecorder(), s, nil,
		func(aipapi.Event) (bool, error) { return true, nil },
		func(error) error { failed = true; return nil })
	if !errors.Is(err, closeErr) || failed || s.closeCount() != 1 {
		t.Fatalf("close failure must be returned without a second terminal: err=%v reported=%v closes=%d", err, failed, s.closeCount())
	}
}
