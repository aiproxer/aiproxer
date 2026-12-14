package streampump

import (
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestPendingEventQueueLazyPresize pins the first-push presize policy and
// that the constructor itself allocates nothing: cap stays zero until the
// first Push, then becomes min(maxLen, 8) for bounded queues and 8 when
// unlimited. Aipapi events are ~664 bytes, so presizing beyond a typical
// per-chunk burst would retain tens of KiB per stream for its whole
// lifetime. The maxLen limit itself is unchanged.
func TestPendingEventQueueLazyPresize(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		maxLen  int
		wantCap int
	}{
		{maxLen: 0, wantCap: 8},
		{maxLen: -1, wantCap: 8},
		{maxLen: 2, wantCap: 2},
		{maxLen: 8, wantCap: 8},
		{maxLen: 32, wantCap: 8},
		{maxLen: 1000, wantCap: 8},
	} {
		q := NewPendingEventQueue(tc.maxLen)
		if cap(q.buf) != 0 {
			t.Fatalf("maxLen=%d: constructor cap=%d, want 0 (lazy)", tc.maxLen, cap(q.buf))
		}
		if err := q.Push(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "d"}); err != nil {
			t.Fatalf("maxLen=%d: push: %v", tc.maxLen, err)
		}
		if got := cap(q.buf); got != tc.wantCap {
			t.Fatalf("maxLen=%d: after first push cap=%d, want %d", tc.maxLen, got, tc.wantCap)
		}
	}

	q := NewPendingEventQueue(2)
	for range 2 {
		if err := q.Push(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "d"}); err != nil {
			t.Fatalf("push within limit: %v", err)
		}
	}
	if err := q.Push(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "d"}); err != ErrPendingQueueFull {
		t.Fatalf("push over limit err=%v, want ErrPendingQueueFull", err)
	}
}

func TestPendingEventQueueInPlaceCompactClearsTail(t *testing.T) {
	t.Parallel()

	var q PendingEventQueue
	for i := range 128 {
		if err := q.Push(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: string(rune('a' + i))}); err != nil {
			t.Fatalf("push %d: %v", i, err)
		}
	}
	oldLen := len(q.buf)

	for range 64 {
		if _, ok := q.PopFront(); !ok {
			t.Fatal("pop: ok=false")
		}
	}

	if q.head != 0 {
		t.Fatalf("head=%d want 0 after compaction", q.head)
	}
	if q.Len() != 64 {
		t.Fatalf("Len=%d want 64", q.Len())
	}

	backing := q.buf[:cap(q.buf)]
	for i := len(q.buf); i < oldLen; i++ {
		if !reflect.DeepEqual(backing[i], aipapi.Event{}) {
			t.Fatalf("backing[%d]=%+v, want zero event", i, backing[i])
		}
	}
}
