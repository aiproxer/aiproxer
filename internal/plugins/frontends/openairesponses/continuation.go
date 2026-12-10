package openairesponses

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openaiwire"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const ProfileID = "openai_responses_v1"

func responseOwner(ctx context.Context) (aipcont.Scope, bool) {
	view, ok := scope.ScopeFromContext(ctx)
	owner := aipcont.Scope{TenantID: view.TenantID.String(), PrincipalID: view.PrincipalID.String()}
	return owner, ok && owner.PrincipalID != ""
}

func (h *Handler) synthesizedStoreFalseDefaults(ctx context.Context) (storeFalseByDefault, storeTrueWithoutPrincipal bool) {
	_, owned := responseOwner(ctx)
	return owned && h.Config.StatelessByDefault, !owned && !h.Config.StrictStore
}

type responseControlError struct {
	status  int
	code    string
	param   string
	message string
}

func (e responseControlError) Error() string { return e.message }

func (w responsesWire) WriteHookError(out http.ResponseWriter, err error) error {
	if control, ok := errors.AsType[responseControlError](err); ok {
		typ := "invalid_request_error"
		if control.status >= 500 {
			typ = "api_error"
		}
		return openaiwire.WriteParamErrorJSON(out, control.status, control.message, typ, control.code, control.param)
	}
	return w.WriteDecodeError(out, err)
}

type continuationTurn struct {
	store  aipcont.Store
	record aipcont.ContinuationRecord
	saved  bool
}

func (h *Handler) prepareContinuation(ctx context.Context, dec *DecodedCreate) error {
	owner, owned := responseOwner(ctx)
	if dec.previousResponseID != "" && !owned {
		return missingPreviousResponse()
	}
	if !owned && dec.store != nil && *dec.store {
		if h.Config.StrictStore {
			return responseControlError{http.StatusBadRequest, "unsupported_parameter", "store", "Storing responses requires an authenticated proxy principal"}
		}
		notStored := false
		dec.store = &notStored
		dec.Call.Extensions[openaicontrols.ResponsesStore] = jsoncodec.RawMessage("false")
		observer, _ := h.Exec.(diag.ProtocolDegradationObserver)
		diag.ReportProtocolDegradation(ctx, h.logger(), observer, diag.DegradedResponsesStoreWithoutPrincipal)
		return nil
	}
	if owned && dec.store == nil && dec.previousResponseID == "" && h.Config.StatelessByDefault {
		notStored := false
		dec.store = &notStored
		dec.Call.Extensions[openaicontrols.ResponsesStore] = jsoncodec.RawMessage("false")
		observer, _ := h.Exec.(diag.ProtocolDegradationObserver)
		diag.ReportProtocolDegradation(ctx, h.logger(), observer, diag.DegradedResponsesStoreStatelessByDefault)
		return nil
	}
	store := owned && (dec.store == nil || *dec.store)
	if !store && dec.previousResponseID == "" {
		return nil
	}

	// A record owns only the input suffix, never the active instruction envelope.
	// Clone before clearing IDs; the decoded call and its restored spill handles
	// are still live at the preparation boundary.
	newItems := aipapi.CloneCall(aipapi.Call{Items: dec.Call.Items}).Items
	for i := range newItems {
		newItems[i].ID = ""
	}
	parentID := storedResponseID(dec.previousResponseID)
	depth := 1
	if dec.previousResponseID != "" {
		trajectory, err := aipcont.Materialize(ctx, aipcont.MaterializeInput{
			Store: h.ContinuationStore, Scope: owner, StartID: parentID,
		})
		if err != nil {
			if errors.Is(err, aipcont.ErrStorageFailure) {
				return responseStorageError()
			}
			return missingPreviousResponse()
		}
		if trajectory.Lineage.ProfileID != ProfileID {
			return missingPreviousResponse()
		}
		// The continuation SDK clones stored records through JSON. The new input
		// is already owned by this request, and can keep its spill handles.
		bounds := aipcont.DefaultBounds()
		if len(newItems) > bounds.MaxMaterializedItems-len(trajectory.Items) {
			return missingPreviousResponse()
		}
		remaining := bounds.MaxMaterializedBytes - trajectory.TotalBytes
		for _, item := range newItems {
			size, err := canonicaljson.WriteItemJSON(io.Discard, item)
			if err != nil || size > remaining {
				return missingPreviousResponse()
			}
			remaining -= size
		}
		call := dec.Call
		call.Items = append(trajectory.Items, newItems...)
		call.Messages = nil
		aipcont.MarkMaterialized(call)
		if err := call.Validate(); err != nil {
			return responseControlError{http.StatusBadRequest, "unsupported_parameter", "input", "Input conflicts with the previous response trajectory"}
		}
		depth += trajectory.ChainDepth
		if strings.HasPrefix(dec.previousResponseID, interactiveResponsePrefix) {
			dec.previousResponseID = storedWireResponseID(parentID)
		}
	}
	if err := dec.Call.Validate(); err != nil {
		return responseControlError{http.StatusBadRequest, "unsupported_parameter", "input", "Input is not a complete response trajectory"}
	}
	if !store {
		return nil
	}

	policy := aipcont.StoragePolicy{Mode: aipcont.PersistencePersistent, TTL: 24 * time.Hour, AllowIncomplete: true, Limits: aipcont.DefaultStorageLimits()}
	id, err := h.ContinuationStore.Reserve(ctx, owner, policy)
	if err != nil {
		h.logger().WarnContext(ctx, "openairesponses: unable to reserve continuation", "error", err)
		if dec.store == nil {
			notStored := false
			dec.store = &notStored
			return nil
		}
		return responseStorageError()
	}
	dec.continuation = &continuationTurn{
		store: h.ContinuationStore,
		record: aipcont.ContinuationRecord{
			ID: id, Scope: owner, PreviousID: parentID, ProfileID: ProfileID,
			InputItems: newItems, Policy: policy, ChainDepth: depth,
			Lineage: aipcont.Lineage{ProfileID: ProfileID},
		},
	}
	return nil
}

func (h *Handler) discardContinuation(ctx context.Context, turn *continuationTurn) {
	if turn == nil || turn.saved {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	err := safety.Call(safety.BoundaryExtension, "delete_response_continuation", func() error {
		return turn.store.Delete(cleanupCtx, turn.record.Scope, turn.record.ID)
	})
	if err != nil {
		_ = safety.Call(safety.BoundaryExtension, "continuation_cleanup_diagnostics", func() error {
			h.logger().WarnContext(ctx, "openairesponses: unable to delete unfinished continuation")
			return nil
		})
	}
}

func (turn *continuationTurn) finish(ctx context.Context, opts EncodeOptions, out []any, status string) error {
	for _, item := range out {
		if m, ok := item.(map[string]any); ok {
			for _, field := range []string{"arguments", "input"} {
				if text, ok := m[field].(string); ok && !utf8.ValidString(text) {
					return fmt.Errorf("openairesponses: output %s text is not valid UTF-8", field)
				}
			}
		}
	}
	items := make([]aipapi.Item, 0, len(out))
	for _, item := range out {
		raw, err := jsoncodec.Marshal(item)
		if err != nil {
			return err
		}
		parsed, _, err := parseOrderedInputItem(raw, opts.namespaceTools, "")
		if err != nil {
			return err
		}
		for _, item := range parsed {
			item.ID = ""
			items = append(items, item)
		}
	}
	input, err := aipapi.MaterializeBlobs(aipapi.Call{Items: turn.record.InputItems})
	if err != nil {
		return err
	}
	turn.record.InputItems = input.Items
	turn.record.OutputItems = items
	turn.record.Terminal = true
	turn.record.Status = aipcont.RecordStatus(status)
	turn.record.MaterializedBytes = aipcont.EstimateItemsBytes(turn.record.InputItems) + aipcont.EstimateItemsBytes(items)
	if err := turn.store.PutTerminal(ctx, turn.record); err != nil {
		return err
	}
	turn.saved = true
	return nil
}

func missingPreviousResponse() error {
	return responseControlError{http.StatusBadRequest, "previous_response_not_found", "previous_response_id", "Previous response was not found"}
}

func responseStorageError() error {
	return responseControlError{http.StatusServiceUnavailable, "storage_error", "store", "Response continuation storage is unavailable"}
}

const (
	interactiveResponsePrefix = "resp_aip_"
	transientResponsePrefix   = interactiveResponsePrefix + "r_"
	storedResponsePrefix      = interactiveResponsePrefix + "s_"
)

func storedWireResponseID(id aipcont.ResponseID) string {
	return storedResponsePrefix + strings.TrimPrefix(id.String(), aipcont.ResponseIDPrefix)
}

func storedResponseID(responseID string) aipcont.ResponseID {
	if payload, ok := strings.CutPrefix(responseID, storedResponsePrefix); ok {
		return aipcont.ResponseID(aipcont.ResponseIDPrefix + payload)
	}
	if strings.HasPrefix(responseID, transientResponsePrefix) {
		return ""
	}
	carrier, ok := strings.CutPrefix(responseID, interactiveResponsePrefix)
	if !ok {
		return aipcont.ResponseID(responseID)
	}
	raw, err := base64.RawURLEncoding.DecodeString(carrier)
	if err != nil {
		return ""
	}
	var data struct {
		StoredID aipcont.ResponseID `json:"c"`
	}
	if jsoncodec.Unmarshal(raw, &data) != nil {
		return ""
	}
	return data.StoredID
}
