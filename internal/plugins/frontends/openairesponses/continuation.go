package openairesponses

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openaiwire"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type continuationProfile struct{ frontendpipe.FrontendProfile }

func (p continuationProfile) CompileProof(ctx context.Context, in frontendpipe.ProofInput) (frontendpipe.ProofOutput, error) {
	if _, ok := responseOwner(ctx); ok {
		return frontendpipe.ProofOutput{}, errors.New("openairesponses: stored responses require canonical execution")
	}
	return p.FrontendProfile.CompileProof(ctx, in)
}

func responseOwner(ctx context.Context) (aipcont.Scope, bool) {
	view, ok := scope.ScopeFromContext(ctx)
	owner := aipcont.Scope{TenantID: view.TenantID.String(), PrincipalID: view.PrincipalID.String()}
	return owner, ok && owner.PrincipalID != ""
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
		dec.Call.Extensions[openaicontrols.ResponsesStore] = json.RawMessage("false")
		observer, _ := h.Exec.(diag.ProtocolDegradationObserver)
		diag.ReportProtocolDegradation(ctx, h.logger(), observer, diag.DegradedResponsesStoreWithoutPrincipal)
		return nil
	}
	store := owned && (dec.store == nil || *dec.store)
	if !store && dec.previousResponseID == "" {
		return nil
	}

	newItems, err := continuationItems(dec.Call.Route, nil, dec.Call.Messages)
	if err != nil {
		if dec.store == nil && dec.previousResponseID == "" {
			h.logger().WarnContext(ctx, "openairesponses: input could not be retained for continuation")
			notStored := false
			dec.store = &notStored
			return nil
		}
		return responseControlError{http.StatusBadRequest, "unsupported_parameter", "input", "Input cannot be retained for continuation"}
	}
	parentID := storedResponseID(dec.previousResponseID)
	depth := 1
	if dec.previousResponseID != "" {
		withInstructions, err := continuationItems(dec.Call.Route, dec.Call.Instructions, dec.Call.Messages)
		if err != nil {
			return responseControlError{http.StatusBadRequest, "unsupported_parameter", "input", "Input cannot be materialized for continuation"}
		}
		trajectory, err := aipcont.Materialize(ctx, aipcont.MaterializeInput{
			Store: h.ContinuationStore, Scope: owner, StartID: parentID, NewInput: newItems,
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
		instructionCount := len(dec.Call.Instructions)
		call := dec.Call
		call.Items = append(withInstructions[:instructionCount:instructionCount], trajectory.Items...)
		call.Instructions = nil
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

func continuationItems(route aipapi.RouteIntent, instructions, messages []aipapi.Message) ([]aipapi.Item, error) {
	if len(instructions) == 0 && len(messages) == 0 {
		return nil, nil
	}
	items, _, err := aipapi.ProjectLegacyToOrderedItems(aipapi.Call{
		Route: route, Instructions: instructions, Messages: messages,
	}, aipapi.DefaultOrderedItemProjectionTarget())
	for i := range items {
		items[i].ID = ""
	}
	return items, err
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
	messages := make([]aipapi.Message, 0, len(out))
	for _, item := range out {
		raw, err := json.Marshal(item)
		if err != nil {
			return err
		}
		message, err := parseInputItem(raw, opts.namespaceTools, "")
		if err != nil {
			return err
		}
		messages = append(messages, message)
	}
	items, err := continuationItems(aipapi.RouteIntent{Selector: "continuation"}, nil, messages)
	if err != nil {
		return err
	}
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
	if json.Unmarshal(raw, &data) != nil {
		return ""
	}
	return data.StoredID
}
