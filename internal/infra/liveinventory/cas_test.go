package liveinventory

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

type heldWrite struct {
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (h *heldWrite) BeforeQuery(ctx context.Context, e *bun.QueryEvent) context.Context {
	if strings.HasPrefix(e.Query, "INSERT INTO live_inventory_slots") && h.armed.Swap(false) {
		close(h.entered)
		select {
		case <-h.release:
		case <-ctx.Done():
		}
	}
	return ctx
}
func (*heldWrite) AfterQuery(context.Context, *bun.QueryEvent) {}

func runCASContract(t *testing.T, a, b *bun.DB, scope string) {
	t.Helper()
	first, err := OpenStore(t.Context(), a)
	require.NoError(t, err)
	second, err := OpenStore(t.Context(), b)
	require.NoError(t, err)
	for _, schedule := range []string{"absent", "reclaim", "revision", "different-slots"} {
		t.Run(schedule, func(t *testing.T) {
			ns := scope + "-" + schedule
			if schedule != "absent" {
				initialOwner := ownerA
				if schedule == "different-slots" {
					initialOwner = ownerB
				}
				_, err := first.Publish(t.Context(), ns, initialOwner, 1, document)
				require.NoError(t, err)
				if schedule == "reclaim" {
					require.NoError(t, first.Expire(t.Context(), ns, ownerA))
				}
			}
			hold := &heldWrite{entered: make(chan struct{}), release: make(chan struct{})}
			a.AddQueryHook(hold)
			hold.armed.Store(true)
			completed := make(chan error, 1)
			go func() { _, err := first.Publish(t.Context(), ns, ownerA, 2, document); completed <- err }()
			select {
			case <-hold.entered:
			case err := <-completed:
				close(hold.release)
				t.Fatalf("writer did not reach SQL fence: %v", err)
			}
			owner, revision := ownerB, int64(1)
			if schedule == "revision" || schedule == "different-slots" {
				owner, revision = ownerA, 3
			}
			var expireErr error
			if schedule == "different-slots" {
				expireErr = second.Expire(t.Context(), ns, ownerB)
			}
			winner, winnerErr := second.Publish(t.Context(), ns, owner, revision, []byte("{}"))
			close(hold.release)
			loserErr := <-completed
			require.NoError(t, expireErr)
			require.NoError(t, winnerErr)
			require.Equal(t, 1, winner.Slot)
			if schedule == "different-slots" {
				require.ErrorIs(t, loserErr, ErrUnavailable)
			} else {
				require.ErrorIs(t, loserErr, ErrConflict)
			}
			got, err := second.Snapshot(t.Context(), ns)
			require.NoError(t, err)
			require.Len(t, got.Sources, 1)
			require.Equal(t, owner, got.Sources[0].Incarnation)
			require.Equal(t, revision, got.Sources[0].Revision)
			require.Equal(t, []byte("{}"), got.Sources[0].Payload)
		})
	}
}
