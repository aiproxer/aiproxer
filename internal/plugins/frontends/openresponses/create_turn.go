package openresponses

import (
	"context"
	"errors"
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

type createStateConfig struct {
	store               aipcont.Store
	scope               aipcont.Scope
	resolver            ContinuationResolver
	bounds              aipcont.Bounds
	policy              aipcont.StoragePolicy
	responseIDSource    ResponseIDSource
	recorderFactory     ContinuationRecorderFactory
	continuationFailure func(error) error
}

func prepareCreateTurnState(ctx context.Context, decoded *DecodedCreate, cfg createStateConfig) (*createEncodeState, error) {
	if decoded == nil || decoded.Call == nil {
		return nil, &frontendpipe.StatusError{
			Status: http.StatusBadRequest, Type: "invalid_request_error",
			Code: "bad_request", Message: "Invalid request",
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	store := cfg.store
	scope := cfg.scope
	if scope.IsZero() {
		scope = continuationScope(decoded)
	}
	persistent := cfg.policy.Mode == aipcont.PersistencePersistent
	record := store != nil && (cfg.policy.Mode == aipcont.PersistenceConnection || decoded.Store)
	var (
		parent      aipcont.ContinuationRecord
		parentSet   bool
		responseID  string
		isReserved  bool
		recordInput []aipapi.Item
	)
	if decoded.PreviousResponseID != "" || record {
		inline, err := aipapi.MaterializeBlobs(aipapi.Call{Items: decoded.Call.Items})
		if err != nil {
			return nil, &frontendpipe.StatusError{
				Status: http.StatusInternalServerError, Type: "server_error",
				Code: "storage_error", Message: "Failed to prepare continuation input",
			}
		}
		recordInput = inline.Items
	}
	if decoded.PreviousResponseID != "" {
		resolver := continuationResolverFor(cfg.resolver, store, cfg.bounds)
		if resolver == nil {
			return nil, cfg.continuationError(aipcont.ErrPreviousResponseNotFound)
		}
		base := *decoded.Call
		base.Items = recordInput
		materialized, parentRecord, err := resolver.ResolveParent(ctx, scope, decoded.PreviousResponseID, base)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, cfg.continuationError(err)
		}
		parent = parentRecord
		parentSet = true
		decoded.Call = &materialized
		if origin := applyParentLineage(&decoded.Model, decoded.Call, &decoded.PreviousResponseID, parent); origin != routing.RouteOriginUnset {
			decoded.RouteOrigin = origin
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// The pipeline validates a fresh request before this owner runs. Only the
	// assembled trajectory needs the complete check here, before Reserve.
	if decoded.PreviousResponseID != "" {
		if err := decoded.Call.Validate(); err != nil {
			return nil, &frontendpipe.StatusError{
				Status: http.StatusBadRequest, Type: "invalid_request_error",
				Code: "bad_request", Message: "Invalid request",
			}
		}
	}
	if decoded.Store && store != nil && persistent {
		reserved, err := store.Reserve(ctx, scope, cfg.policy)
		if err != nil {
			return nil, &frontendpipe.StatusError{
				Status: http.StatusInternalServerError, Type: "server_error",
				Code: "storage_error", Message: "Failed to prepare response storage",
			}
		}
		responseID = reserved.String()
		isReserved = true
	}
	if responseID == "" {
		ids := cfg.responseIDSource
		if ids == nil {
			ids = systemResponseIDSource{}
		}
		responseID = ids.NewResponseID()
	}

	var observer aipcont.StreamObserver
	var surface *frontendpipe.ContinuationSurfaceTracker
	var baseLineage aipcont.Lineage
	var baseNative []aipcont.NativeRequirement
	if record {
		lineage := aipcont.Lineage{
			ProfileID: DefaultProfile, Model: decoded.Model, RouteSelector: decoded.Call.Route.Selector,
			ResolvedModelRoute: decoded.RouteOrigin == routing.RouteOriginNamedModel,
		}
		var nativeRequirements []aipcont.NativeRequirement
		requirements := aipapi.DeriveProtocolRequirements(*decoded.Call)
		if parentSet {
			lineage, nativeRequirements = routing.InheritContinuationLineage(lineage, parent.Lineage, parent.NativeRequirements)
		}
		previous := aipcont.ResponseID(decoded.PreviousResponseID)
		depth := parent.ChainDepth + 1
		recorderFactory := cfg.recorderFactory
		if recorderFactory == nil {
			recorderFactory = defaultContinuationRecorderFactory()
		}
		rec := aipcont.ContinuationRecord{
			ID:                 aipcont.ResponseID(responseID),
			Scope:              scope,
			PreviousID:         previous,
			ProfileID:          DefaultProfile,
			Lineage:            lineage,
			InputItems:         recordInput,
			Requirements:       requirements,
			Policy:             cfg.policy,
			ChainDepth:         depth,
			NativeRequirements: nativeRequirements,
		}
		baseLineage = rec.Lineage
		baseNative = append([]aipcont.NativeRequirement(nil), rec.NativeRequirements...)
		surface = &frontendpipe.ContinuationSurfaceTracker{}
		observer = recorderFactory.NewRecorder(store, rec)
	}
	state := &createEncodeState{
		decoded:     decoded,
		responseID:  responseID,
		store:       store,
		scope:       scope,
		surface:     surface,
		baseLineage: baseLineage,
		baseNative:  baseNative,
		custody: &reservationCustody{
			store:      store,
			scope:      scope,
			responseID: responseID,
			observer:   observer,
			held:       isReserved,
		},
	}
	if parentSet {
		state.continuationConstraint = routing.ContinuationConstraintFor(parent.Lineage, parent.NativeRequirements)
	}
	return state, nil
}

func (cfg createStateConfig) continuationError(err error) error {
	if cfg.continuationFailure != nil {
		return cfg.continuationFailure(err)
	}
	if errors.Is(err, aipcont.ErrStorageFailure) || errors.Is(err, context.DeadlineExceeded) {
		return &frontendpipe.StatusError{
			Status: http.StatusInternalServerError, Type: "server_error",
			Code: "storage_error", Message: "Continuation storage is unavailable",
		}
	}
	return &frontendpipe.StatusError{
		Status: http.StatusBadRequest, Type: "invalid_request_error",
		Code: execerr.PreviousResponseNotFoundCode, Message: execerr.PreviousResponseNotFoundMessage,
	}
}

type continuationLineageSetter interface {
	SetLineage(aipcont.Lineage, []aipcont.NativeRequirement)
}

type continuationReasoningDialectSetter interface {
	SetReasoningDialects([]aipapi.ReasoningDialect)
}

func (s *createEncodeState) applySurfaceTo(observer aipcont.StreamObserver) {
	if s == nil || s.surface == nil || observer == nil {
		return
	}
	revision := s.surface.Revision()
	if s.surfaceApplied && revision == s.appliedSurfaceRevision {
		return
	}
	surface, seen, revision := s.surface.SnapshotRevision()
	s.surfaceApplied = true
	s.appliedSurfaceRevision = revision
	if setter, ok := observer.(continuationLineageSetter); ok {
		lineage, native := frontendpipe.ApplyContinuationSurface(s.baseLineage, s.baseNative, surface, seen)
		setter.SetLineage(lineage, native)
	}
	if setter, ok := observer.(continuationReasoningDialectSetter); ok {
		setter.SetReasoningDialects(surface.ReasoningDialects)
	}
}

func observeCreateStream(call *aipapi.Call, state *createEncodeState, inner aipapi.EventStream) aipapi.EventStream {
	if inner == nil {
		return nil
	}
	stream := newAllowedToolsStream(call, inner)
	if state == nil || state.custody == nil || state.custody.observer == nil {
		return stream
	}
	observed := &observedEventStream{EventStream: stream, observer: state.custody.observer, applySurface: state.applySurfaceTo}
	state.applySurfaceTo(state.custody.observer)
	if candidate, ok := state.custody.observer.(continuationReservationOwner); ok && candidate.OwnsContinuationReservation() {
		state.custody.owner = candidate
		state.custody.held = false
	}
	return observed
}
