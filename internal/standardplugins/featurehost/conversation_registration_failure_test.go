package featurehost

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	cv "github.com/aiproxer/aiproxer/internal/infra/conversationview"
	"github.com/aiproxer/aiproxer/internal/infra/db"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	_ "modernc.org/sqlite"
)

// registrationFailureStore reproduces a durable store whose A-leg row cannot be
// created: the store owns a real conversation view, but every CreateALeg call
// is refused (an exhausted authority, a rejected identifier, a storage outage).
type registrationFailureStore struct {
	*cv.AuthorizedReferenceStore
	err error
}

func (s registrationFailureStore) CreateALeg(ctx context.Context, aLegID string) error {
	if s.err != nil {
		return s.err
	}
	return s.AuthorizedReferenceStore.CreateALeg(ctx, aLegID)
}

func newRegistrationFailureStore(t *testing.T, err error) cv.Store {
	t.Helper()
	a, aerr := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	require.NoError(t, aerr)
	return registrationFailureStore{
		AuthorizedReferenceStore: cv.NewAuthorizedReferenceStore(cv.NewReferenceStore(), a),
		err:                      err,
	}
}

func steeringRequest() cv.PutSteeringRequest {
	return cv.PutSteeringRequest{
		OverlayID:           "overlay-1",
		Message:             cv.StoredMessageV1{Role: aipapi.RoleSystem, Text: "steering"},
		Placement:           cv.StoredPlacement{Kind: cv.PlacementStablePrefix},
		AnchorMissingPolicy: cv.AnchorStablePrefixFallback,
		Reason:              "test",
	}
}

// TestConversationStore_DroppedRegistrationSurfacesTheStoreRefusal regression-locks
// the auto-registration seam: a refused A-leg creation must be reported, not
// swallowed. Before the fix the wrapper discarded CreateALeg's error and the
// overlay write answered with a later ErrALegNotFound, which hid the real
// refusal (an ended context, an authority refusal, a storage outage) from the
// caller. Both overlay writers share the seam.
func TestConversationStore_DroppedRegistrationSurfacesTheStoreRefusal(t *testing.T) {
	t.Parallel()

	cause := errors.New("conversationview: a-leg registration refused")
	for _, tc := range []struct {
		name  string
		write func(context.Context, cv.Store, string) error
	}{
		{
			name: "put_steering",
			write: func(ctx context.Context, store cv.Store, aLegID string) error {
				_, err := store.PutSteering(ctx, aLegID, steeringRequest())
				return err
			},
		},
		{
			name: "tag_never_backend",
			write: func(ctx context.Context, store cv.Store, aLegID string) error {
				identity, ierr := conversationprojection.MessageIdentityOf(
					aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}})
				if ierr != nil {
					return ierr
				}
				_, err := store.TagNeverBackend(ctx, aLegID, []cv.TagRequest{{Identity: identity, Reason: "test"}})
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wrapped := wrapConversationStore(newRegistrationFailureStore(t, cause))
			err := tc.write(context.Background(), wrapped, "aLeg-1")
			require.Error(t, err)
			require.ErrorIs(t, err, cause)
			require.NotErrorIs(t, err, cv.ErrALegNotFound,
				"a refused registration must not be replaced by a later not-found answer")
		})
	}
}

// TestConversationStore_RegistrationFailureKeepsCancellationClassifiable pins the
// cancellation contract through the same seam: an ended context stays
// errors.Is(err, context.Canceled), so callers that already classify cancellation
// keep doing so instead of reading an opaque write failure.
func TestConversationStore_RegistrationFailureKeepsCancellationClassifiable(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	wrapped := wrapConversationStore(newRegistrationFailureStore(t, context.Canceled))
	_, err := wrapped.PutSteering(ctx, "aLeg-1", steeringRequest())
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled)
}

func TestConversationStore_DurableRegistrationCanceledAfterInsert(t *testing.T) {
	t.Parallel()

	sqlDB, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	bunDB, err := db.NewBunDB(sqlDB, db.DialectSQLite)
	require.NoError(t, err)
	require.NoError(t, cv.EnsureSchema(t.Context(), bunDB))
	store := cv.NewBunStore(bunDB)
	const aLegID = "existing-a-leg"
	require.NoError(t, store.CreateALeg(t.Context(), aLegID))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	bunDB.AddQueryHook(cancelAfterFailedALegInsert{cancel: cancel})

	_, err = wrapConversationStore(store).PutSteering(ctx, aLegID, steeringRequest())
	require.ErrorIs(t, ctx.Err(), context.Canceled, "duplicate insert must trigger cancellation")
	require.ErrorIs(t, err, context.Canceled)
}

type cancelAfterFailedALegInsert struct{ cancel context.CancelFunc }

func (cancelAfterFailedALegInsert) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (h cancelAfterFailedALegInsert) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if event.Err != nil && strings.HasPrefix(event.Query, "INSERT INTO a_legs(") {
		h.cancel()
	}
}

// TestConversationStore_RegisteredALegStillAcceptsOverlays keeps the successful
// path pinned: a store that can create the A-leg still writes the overlay, so the
// error propagation above does not narrow which stores work.
func TestConversationStore_RegisteredALegStillAcceptsOverlays(t *testing.T) {
	t.Parallel()

	wrapped := wrapConversationStore(newRegistrationFailureStore(t, nil))
	ctx := context.Background()
	creator, ok := wrapped.(interface {
		CreateALeg(context.Context, string) error
	})
	require.True(t, ok, "the wrapper must expose the store's A-leg registration seam")
	require.NoError(t, creator.CreateALeg(ctx, "aLeg-1"))
	state, err := wrapped.PutSteering(ctx, "aLeg-1", steeringRequest())
	require.NoError(t, err)
	require.Equal(t, "overlay-1", state.OverlayID)
}
