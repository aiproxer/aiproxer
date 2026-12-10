package continuation_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	filestore "github.com/aiproxer/aiproxer/internal/infra/continuation"
	"github.com/aiproxer/aiproxer/internal/testkit/tempdir"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/stretchr/testify/require"
)

func TestFileStore_RejectsInvalidArgumentTextBeforeWrite(t *testing.T) {
	for _, output := range []bool{false, true} {
		t.Run(map[bool]string{false: "input", true: "output"}[output], func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(tempdir.Canonical(t), "records.json")
			store, err := filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
			require.NoError(t, err)
			owner := aipcont.Scope{TenantID: "tenant", PrincipalID: "alice"}
			id, err := store.Reserve(ctx, owner, aipcont.StoragePolicy{Mode: aipcont.PersistencePersistent})
			require.NoError(t, err)
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			items := []aipapi.Item{{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "work", Arguments: string([]byte{0xff})}}}
			record := aipcont.ContinuationRecord{ID: id, Scope: owner, Terminal: true}
			if output {
				record.OutputItems = items
			} else {
				record.InputItems = items
			}
			var invalid *aipapi.ValidationError
			err = store.PutTerminal(ctx, record)
			require.True(t, errors.As(err, &invalid), "expected typed text validation error, got %v", err)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, before, after, "rejected text must not replace stored bytes")
			require.NoError(t, store.Close())
			reopened, err := filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
			require.NoError(t, err)
			defer func() { _ = reopened.Close() }()
			_, err = reopened.Get(ctx, owner, id)
			require.ErrorIs(t, err, aipcont.ErrPreviousResponseNotFound)
			items[0].ToolCall.Arguments = "not JSON {"
			require.NoError(t, reopened.PutTerminal(ctx, record), "rejection must retain reservation")
			got, err := reopened.Get(ctx, owner, id)
			require.NoError(t, err)
			if output {
				require.Equal(t, "not JSON {", got.OutputItems[0].ToolCall.Arguments)
			} else {
				require.Equal(t, "not JSON {", got.InputItems[0].ToolCall.Arguments)
			}
		})
	}
}

func TestStreamRecorder_ArgumentDeltasRemainExact(t *testing.T) {
	for _, text := range []string{"", " \t\r\n", "not JSON {", `"{\"path\":\"secret\"}"`} {
		sink := &terminalStatusRecorder{}
		recorder := aipcont.NewStreamRecorder(sink, aipcont.ContinuationRecord{}, func() {})
		recorder.Observe(t.Context(), aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "c", ToolName: "work"})
		split := len(text) / 2
		for _, delta := range []string{text[:split], text[split:]} {
			recorder.Observe(t.Context(), aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c", Delta: delta})
		}
		recorder.Observe(t.Context(), aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: "c"})
		recorder.Observe(t.Context(), aipapi.Event{Kind: aipapi.EventResponseFinished, ResponseStatus: "completed"})
		require.Equal(t, 1, sink.calls)
		require.Len(t, sink.record.OutputItems, 1)
		require.Equal(t, text, sink.record.OutputItems[0].ToolCall.Arguments)
		require.NoError(t, recorder.Close())
	}
}

func TestStreamRecorder_FragmentedArgumentAssemblyDoesNotAmplify(t *testing.T) {
	const size, fragment = 262144, 64
	argument := strings.Repeat("x", size)
	sink := &terminalStatusRecorder{}
	recorder := aipcont.NewStreamRecorder(sink, aipcont.ContinuationRecord{}, func() {})
	recorder.Observe(t.Context(), aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "c", ToolName: "work"})
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	for offset := 0; offset < size; offset += fragment {
		recorder.Observe(t.Context(), aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c", Delta: argument[offset : offset+fragment]})
	}
	recorder.Observe(t.Context(), aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: "c"})
	recorder.Observe(t.Context(), aipapi.Event{Kind: aipapi.EventResponseFinished, ResponseStatus: "completed"})
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	require.Equal(t, 1, sink.calls)
	require.Len(t, sink.record.OutputItems, 1)
	require.Equal(t, argument, sink.record.OutputItems[0].ToolCall.Arguments)
	allocated := after.TotalAlloc - before.TotalAlloc
	require.Less(t, allocated, uint64(32<<20), "fragmented assembly must not copy consumed prefixes quadratically")
	require.NoError(t, recorder.Close())
}
