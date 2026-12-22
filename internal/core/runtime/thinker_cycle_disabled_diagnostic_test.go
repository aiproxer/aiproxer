package runtime_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestExecutorDisabledThinkerCycleEmitsOneTimeWarning(t *testing.T) {
	t.Parallel()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	opens := map[string]int{"a": 0, "b": 0}
	logs := &bytes.Buffer{}
	ex := runtime.TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = &sequenceRng{vals: []int{0}}
	ex.Log = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ex.Backends = affinityTestBackends(opens, nil, "a", "b")
	for range 2 {
		stream, err := ex.Execute(context.Background(), affinityTestCall("[thinker]a:m1^[weight=1]b:m2", uniqueSessionID(t)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := aipapi.Collect(context.Background(), stream); err != nil {
			t.Fatal(err)
		}
	}
	out := logs.String()
	if got := strings.Count(out, `"msg":"thinker_cycle_disabled"`); got != 1 {
		t.Fatalf("thinker_cycle_disabled log count = %d, want 1; logs:\n%s", got, out)
	}
	if !strings.Contains(out, `"level":"WARN"`) {
		t.Fatalf("thinker_cycle_disabled warning missing WARN level; logs:\n%s", out)
	}
}
