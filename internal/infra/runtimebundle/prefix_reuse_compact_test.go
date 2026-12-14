package runtimebundle_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

func compactHistoryBody(history []string, temperature float64) string {
	return fmt.Sprintf(`{"messages":[%s],"model":"prefix-fixture:fixture-model","temperature":%g,"stream":false}`, strings.Join(history, ","), temperature)
}

func compactCallContents(t *testing.T, call aipapi.Call) []string {
	t.Helper()
	normalized := aipapi.NormalizedItems(call)
	out := make([]string, 0, len(normalized))
	for i, item := range normalized {
		if item.Kind != aipapi.ItemKindMessage {
			t.Fatalf("item %d kind=%s, want message", i, item.Kind)
		}
		if len(item.Content) != 1 {
			t.Fatalf("item %d content=%d", i, len(item.Content))
		}
		part := item.Content[0]
		if part.TextBlob == nil {
			out = append(out, part.Text)
			continue
		}
		r, err := part.TextBlob.Open()
		if err != nil {
			t.Fatalf("item %d blob open: %v", i, err)
		}
		payload, readErr := io.ReadAll(r)
		closeErr := r.Close()
		if readErr != nil || closeErr != nil {
			t.Fatalf("item %d blob read=%v close=%v", i, readErr, closeErr)
		}
		out = append(out, string(payload))
	}
	return out
}

// A ranged capture must verify and stage a resumed spilled prefix without
// reserving a second full-history copy while the existing codec executes.
func TestPrefixReuseHTTP_SpilledResumeSkipsFullHistoryReplay(t *testing.T) {
	huge := strings.Repeat("x", 106450)
	first := fmt.Sprintf(`{"role":"user","content":%q}`, huge)
	answer := `{"role":"assistant","content":"answer"}`
	next := `{"role":"user","content":"next"}`
	last := `{"role":"user","content":"last"}`
	secondBody := compactHistoryBody([]string{first, answer, next}, 0.25)
	thirdBody := compactHistoryBody([]string{first, answer, next, answer, last}, 0.5)
	bodyLimit := int64(max(len(secondBody), len(thirdBody)))

	f := newPrefixHTTPFixture(t, prefixHTTPPolicy, func(f *prefixHTTPFixture) {
		f.cfg.Server.MaxRequestBodyBytes = bodyLimit * 4
		f.cfg.Server.MaxInflightDecodeBytes = bodyLimit * 4
	})

	var calls int
	var observedContents [][]string
	var temperatures []float64
	f.open = func(_ context.Context, call aipapi.Call) (aipapi.ManagedEventStream, error) {
		calls++
		observedContents = append(observedContents, compactCallContents(t, call))
		if call.Options.Temperature == nil {
			t.Fatal("current temperature missing")
		}
		temperatures = append(temperatures, *call.Options.Temperature)
		return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "answer"}, {Kind: aipapi.EventResponseFinished, ResponseStatus: "completed"}}), nil
	}

	seed := f.post(t, compactHistoryBody([]string{first}, 0.1), nil)
	if seed.Code != http.StatusOK {
		t.Fatalf("seed HTTP=%d body=%s", seed.Code, seed.Body.String())
	}
	if seed.Header().Get(aipsdk.HeaderResumeToken) == "" {
		t.Fatal("seed did not exercise issued resume carriers")
	}
	if got := prefixHTTPStats(t, f.gen); got.VerifiedResumes != 0 || got.Entries != 1 {
		t.Fatalf("seed did not stage independently: %+v", got)
	}

	limiter, ok := f.ps.DecodeAdmission.(*decodeqos.Limiter)
	if !ok {
		t.Fatal("real HTTP decode limiter unavailable")
	}
	// Hold enough inflight budget that the next capture still fits its tail and
	// suffix but cannot reserve a second complete body for replay.
	hold := limiter.ByteLimit() - int64(len(secondBody)) - 4096
	releaseHold, retained, err := limiter.TryRetain(t.Context(), hold)
	if err != nil || !retained {
		t.Fatalf("could not pin replay-excluding decode budget: retained=%t err=%v", retained, err)
	}
	defer releaseHold()

	resume := f.post(t, secondBody, seed.Header())
	if resume.Code != http.StatusOK {
		t.Fatalf("resume HTTP=%d body=%s", resume.Code, resume.Body.String())
	}
	if calls != 2 || len(observedContents) != 2 {
		t.Fatalf("resume did not reach execution exactly once: calls=%d", calls)
	}
	if got := observedContents[1]; len(got) != 3 || got[0] != huge || got[1] != "answer" || got[2] != "next" {
		t.Fatalf("compact resume changed current history/suffix: %+v", got)
	}
	if temperatures[1] != 0.25 {
		t.Fatalf("resumed controls were not current: temperature=%g", temperatures[1])
	}
	stats := prefixHTTPStats(t, f.gen)
	if stats.Hits != 1 || stats.VerifiedResumes != 1 || stats.VerifiedItems != 1 {
		t.Fatalf("spilled resume lost verified prefix under full-replay-excluding budget: %+v", stats)
	}

	nextTurn := f.post(t, thirdBody, seed.Header())
	if nextTurn.Code != http.StatusOK {
		t.Fatalf("second resume HTTP=%d body=%s", nextTurn.Code, nextTurn.Body.String())
	}
	if calls != 3 {
		t.Fatalf("second resume calls=%d", calls)
	}
	if got := observedContents[2]; len(got) != 5 || got[0] != huge || got[1] != "answer" || got[2] != "next" || got[3] != "answer" || got[4] != "last" || temperatures[2] != 0.5 {
		t.Fatalf("staged compact turn changed current content or controls: contents=%v temperature=%g", got, temperatures[2])
	}
	stats = prefixHTTPStats(t, f.gen)
	if stats.VerifiedResumes != 2 || stats.VerifiedItems != 4 || stats.Entries != 1 {
		t.Fatalf("compact resume did not publish staged exact items for the next turn: %+v", stats)
	}

	// A compact semantic error must replay the original body before effects so
	// the original codec keeps its typed error, ordering and absolute offsets.
	releaseHold()
	for _, malformed := range []string{
		compactHistoryBody([]string{first, `{"role":123}`}, 0.75),
		strings.Replace(compactHistoryBody([]string{first, `{"role":"user","content":"next"}`}, 0.75), `"stream":false`, `"stream":false,"n":2`, 1),
	} {
		cold := f.post(t, malformed, nil)
		before := calls
		resumed := f.post(t, malformed, seed.Header())
		if resumed.Code != cold.Code || resumed.Body.String() != cold.Body.String() {
			t.Fatalf("compact error changed original wire response: cold=%d %q resumed=%d %q", cold.Code, cold.Body.String(), resumed.Code, resumed.Body.String())
		}
		if calls != before {
			t.Fatal("compact error reached execution before replaying the original codec")
		}
	}
}
