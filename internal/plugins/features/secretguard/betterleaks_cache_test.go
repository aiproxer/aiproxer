package secretguard

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/aiproxer/aiproxer/internal/plugins/features/secretguard/engine"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func memoFragment(location, text string) LogicalFragment {
	return LogicalFragment{Location: location, Kind: FragmentText, Text: text}
}

func TestScanFragmentsScopedMemoizesCleanFragments(t *testing.T) {
	t.Parallel()
	scanner := newTestBetterLeaksScanner(t)
	clean := memoFragment("items[0].content[0]", strings.Repeat("x", 1024))
	hit := memoFragment("items[1].content[0]", "token = "+adapterGitHubToken+" end")

	first, err := scanner.scanFragments(context.Background(), "session-a", []LogicalFragment{clean, hit})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Findings) == 0 {
		t.Fatal("expected findings for token fragment")
	}

	// The clean fragment is served from the memo on the second turn; the
	// finding-bearing fragment rescans and reports at its new location.
	relocatedHit := memoFragment("items[7].content[0]", hit.Text)
	second, err := scanner.scanFragments(context.Background(), "session-a", []LogicalFragment{clean, relocatedHit})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Findings) != len(first.Findings) {
		t.Fatalf("rescan findings = %d, want %d", len(second.Findings), len(first.Findings))
	}
	for _, finding := range second.Findings {
		if finding.Location != "items[7].content[0]" {
			t.Fatalf("rescanned location = %q, want items[7].content[0]", finding.Location)
		}
	}
	hits, _ := scanner.cache.stats()
	if hits != 1 {
		t.Fatalf("cache hits = %d, want exactly 1 (the clean fragment only)", hits)
	}
}

func TestScanFragmentsScopedMemoIsSessionScoped(t *testing.T) {
	t.Parallel()
	scanner := newTestBetterLeaksScanner(t)
	fragment := memoFragment("items[0].content[0]", strings.Repeat("y", 512))

	if _, err := scanner.scanFragments(context.Background(), "session-a", []LogicalFragment{fragment}); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.scanFragments(context.Background(), "session-b", []LogicalFragment{fragment}); err != nil {
		t.Fatal(err)
	}
	hits, misses := scanner.cache.stats()
	if hits != 0 || misses < 2 {
		t.Fatalf("hits=%d misses=%d, want 0 hits and at least 2 misses across scopes", hits, misses)
	}

	// The unscoped entry point never consults the memo.
	if _, err := scanner.scanFragments(context.Background(), "", []LogicalFragment{fragment}); err != nil {
		t.Fatal(err)
	}
	hits, _ = scanner.cache.stats()
	if hits != 0 {
		t.Fatalf("unscoped scan produced %d cache hits, want 0", hits)
	}
}

func memoGeneration(t *testing.T) *GenerationServices {
	t.Helper()
	generation, err := BuildGenerationServices(DetectorPolicy{BetterLeaks: benchmarkBetterLeaksPolicy()}, engine.NewDisabledSource())
	if err != nil {
		t.Fatal(err)
	}
	return generation
}

func memoTurnCall(sessionID string, fragments []string) *aipapi.Call {
	call := &aipapi.Call{Session: aipapi.SessionRef{AuthoritativeSessionID: sessionID, ClientSessionID: "client-hint"}}
	for _, text := range fragments {
		call.Items = append(call.Items, aipapi.Item{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
		})
	}
	return call
}

func TestScanCallRedactRescansHistorySecretAndReplaysCleanHistory(t *testing.T) {
	t.Parallel()
	generation := memoGeneration(t)
	clean := strings.Repeat("a", 512)
	secret := "output token=" + adapterGitHubToken
	latest := "please continue"

	first := memoTurnCall("session-redact", []string{clean, secret})
	out1, err := scanCall(context.Background(), first, nil, modeRedact, DefaultScanMaxBytes, generation)
	if err != nil {
		t.Fatal(err)
	}
	if out1.MutationCount == 0 || len(out1.Findings) == 0 {
		t.Fatalf("first turn mutations=%d findings=%d, want redaction", out1.MutationCount, len(out1.Findings))
	}
	if strings.Contains(first.Items[1].Content[0].Text, adapterGitHubToken) {
		t.Fatal("first turn left the token in place")
	}

	hitsBefore, _ := generation.betterLeaks.cache.stats()
	// The client resends its original history plus one new fragment. The
	// clean history fragment is served from the memo; the historical secret
	// fragment rescans and must still be found and redacted on this turn.
	second := memoTurnCall("session-redact", []string{clean, secret, latest})
	out2, err := scanCall(context.Background(), second, nil, modeRedact, DefaultScanMaxBytes, generation)
	if err != nil {
		t.Fatal(err)
	}
	if len(out2.Findings) == 0 {
		t.Fatal("second turn lost the historical finding")
	}
	if strings.Contains(second.Items[1].Content[0].Text, adapterGitHubToken) {
		t.Fatal("second turn leaked the historical token unredacted")
	}
	hitsAfter, _ := generation.betterLeaks.cache.stats()
	if hits := hitsAfter - hitsBefore; hits != 1 {
		t.Fatalf("second turn memo hits = %d, want exactly 1 (the clean history fragment)", hits)
	}
}

func TestScanCallMemoRequiresAuthoritativeSession(t *testing.T) {
	t.Parallel()
	generation := memoGeneration(t)
	text := strings.Repeat("b", 512)
	build := func() *aipapi.Call {
		return &aipapi.Call{
			Session: aipapi.SessionRef{ClientSessionID: "client-only"},
			Items: []aipapi.Item{{
				Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
			}},
		}
	}
	for range 2 {
		call := build()
		if _, err := scanCall(context.Background(), call, nil, modeScan, DefaultScanMaxBytes, generation); err != nil {
			t.Fatal(err)
		}
	}
	hits, _ := generation.betterLeaks.cache.stats()
	if hits != 0 {
		t.Fatalf("client-hint-only sessions produced %d memo hits, want 0", hits)
	}
}

func TestScanCallMemoEditedHistoryRescans(t *testing.T) {
	t.Parallel()
	generation := memoGeneration(t)
	clean := strings.Repeat("c", 512)
	edited := clean + " token=" + adapterGitHubToken

	first := memoTurnCall("session-edit", []string{clean})
	if out, err := scanCall(context.Background(), first, nil, modeScan, DefaultScanMaxBytes, generation); err != nil || len(out.Findings) != 0 {
		t.Fatalf("first turn err=%v findings=%d, want clean", err, len(out.Findings))
	}
	second := memoTurnCall("session-edit", []string{edited})
	out, err := scanCall(context.Background(), second, nil, modeScan, DefaultScanMaxBytes, generation)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Findings) == 0 {
		t.Fatal("edited history fragment was not rescanned")
	}
}

func TestBetterLeaksCacheKeyUsesCryptographicDigest(t *testing.T) {
	t.Parallel()
	cache := newBetterLeaksFragmentCache()
	key := cache.keyFor("session-a", "content")
	if got := unsafe.Sizeof(key.hash); got != 32 {
		t.Fatalf("cache key hash size = %d bytes, want a 32-byte cryptographic digest gating detector bypass", got)
	}
	if again := cache.keyFor("session-a", "content"); again != key {
		t.Fatal("same scope and content must produce the same cache key")
	}
	if rawKey := cache.keyForBytes("session-a", []byte("content")); rawKey != key {
		t.Fatal("raw bytes and text with identical content must produce the same cache key")
	}
	if other := cache.keyFor("session-a", "other content"); other == key {
		t.Fatal("different content must produce a different cache key")
	}
	if scoped := cache.keyFor("session-b", "content"); scoped == key {
		t.Fatal("different scope must produce a different cache key")
	}
}

func TestScanFragmentsScopedDirtyFragmentIsRescanned(t *testing.T) {
	t.Parallel()
	scanner := newTestBetterLeaksScanner(t)
	dirty := memoFragment("items[0].content[0]", "token = "+adapterGitHubToken+" end")

	first, err := scanner.scanFragments(context.Background(), "session-a", []LogicalFragment{dirty})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Findings) == 0 {
		t.Fatal("expected findings for token fragment")
	}
	hitsBefore, _ := scanner.cache.stats()
	second, err := scanner.scanFragments(context.Background(), "session-a", []LogicalFragment{dirty})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Findings) != len(first.Findings) {
		t.Fatalf("rescan findings = %d, want %d", len(second.Findings), len(first.Findings))
	}
	hitsAfter, _ := scanner.cache.stats()
	if hitsAfter != hitsBefore {
		t.Fatalf("dirty fragment gained %d memo hits, want 0: finding-bearing fragments must be rescanned, not replayed", hitsAfter-hitsBefore)
	}
}

func TestScanFragmentsScopedLargeCleanHistoryStaysCached(t *testing.T) {
	t.Parallel()
	scanner := newTestBetterLeaksScanner(t)
	const (
		count = 70
		size  = 1 << 20
	)
	fragments := make([]LogicalFragment, count)
	for i := range fragments {
		prefix := fmt.Sprintf("history-%03d-", i)
		fragments[i] = memoFragment(fmt.Sprintf("items[%d].content[0]", i), prefix+strings.Repeat("x", size-len(prefix)))
	}
	first, err := scanner.scanFragments(context.Background(), "session-a", fragments)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Findings) != 0 {
		t.Fatalf("clean history produced %d findings, want 0", len(first.Findings))
	}
	hitsBefore, _ := scanner.cache.stats()
	second, err := scanner.scanFragments(context.Background(), "session-a", fragments)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Findings) != 0 {
		t.Fatalf("clean history rescan produced %d findings, want 0", len(second.Findings))
	}
	hitsAfter, _ := scanner.cache.stats()
	if hits := hitsAfter - hitsBefore; hits != count {
		t.Fatalf("second turn memo hits = %d, want all %d large clean fragments cached", hits, count)
	}
}

func TestScanFragmentsScopedFindingCap(t *testing.T) {
	t.Parallel()
	scanner := newTestBetterLeaksScanner(t)
	scanner.maxFindings = 2
	secret := func(i int) LogicalFragment {
		return memoFragment(fmt.Sprintf("items[%d].content[0]", i), fmt.Sprintf("pad-%d token = ", i)+adapterGitHubToken+" end")
	}
	clean := memoFragment("items[9].content[0]", strings.Repeat("y", 128))

	result, err := scanner.scanFragments(context.Background(), "session-a", []LogicalFragment{secret(0), secret(1), secret(2)})
	if !errors.Is(err, errBetterLeaksFindingCap) {
		t.Fatalf("err = %v, want finding-cap error", err)
	}
	if len(result.Findings) != 2 {
		t.Fatalf("findings = %d, want capped at 2", len(result.Findings))
	}

	result, err = scanner.scanFragments(context.Background(), "session-a", []LogicalFragment{secret(0), secret(1), clean})
	if err != nil {
		t.Fatalf("clean fragment after cap err = %v, want nil", err)
	}
	if len(result.Findings) != 2 {
		t.Fatalf("findings = %d, want 2", len(result.Findings))
	}
}

func TestBetterLeaksFragmentCacheEvictsOldestBeyondBound(t *testing.T) {
	t.Parallel()
	cache := newBetterLeaksFragmentCache()
	first := cache.keyFor("session-a", "fragment")
	cache.put(first)
	for i := 1; i <= betterLeaksCacheMaxEntries; i++ {
		cache.put(cache.keyFor("session-a", fmt.Sprintf("fragment-%d", i)))
	}
	cache.mu.Lock()
	entries := len(cache.entries)
	cache.mu.Unlock()
	if entries != betterLeaksCacheMaxEntries {
		t.Fatalf("entries = %d, want bound %d", entries, betterLeaksCacheMaxEntries)
	}
	if cache.get(first) {
		t.Fatal("oldest entry survived eviction")
	}
	if last := cache.keyFor("session-a", fmt.Sprintf("fragment-%d", betterLeaksCacheMaxEntries)); !cache.get(last) {
		t.Fatal("newest entry was evicted")
	}
}

func TestScanFragmentsScopedConcurrentCleanScans(t *testing.T) {
	t.Parallel()
	scanner := newTestBetterLeaksScanner(t)
	fragment := memoFragment("items[0].content[0]", strings.Repeat("z", 512))
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := scanner.scanFragments(context.Background(), "session-a", []LogicalFragment{fragment})
			if err == nil && len(result.Findings) != 0 {
				err = fmt.Errorf("clean fragment produced %d findings", len(result.Findings))
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

// The memo is a bounded best-effort accelerator, not a residency
// guarantee (see docs/secrets-guard.md): a clean history that fits the
// bound replays with a hit per fragment, while replaying one more
// distinct fragment than the bound misses on every fragment because
// each miss re-puts its key and evicts the next unread entry.
func TestBetterLeaksFragmentCacheSequentialReplayWithinAndBeyondCapacity(t *testing.T) {
	t.Parallel()
	replay := func(count int) int {
		cache := newBetterLeaksFragmentCache()
		keys := make([]betterLeaksCacheKey, 0, count)
		for i := range count {
			key := cache.keyFor("session-a", fmt.Sprintf("fragment-%d", i))
			keys = append(keys, key)
			cache.put(key)
		}
		// Mirror a real turn: a miss rescans clean and re-puts the key
		// before the next fragment is consulted (scanOneFragment).
		hits := 0
		for _, key := range keys {
			if cache.get(key) {
				hits++
				continue
			}
			cache.put(key)
		}
		return hits
	}
	if hits := replay(betterLeaksCacheMaxEntries); hits != betterLeaksCacheMaxEntries {
		t.Fatalf("at-capacity sequential replay hits = %d, want %d", hits, betterLeaksCacheMaxEntries)
	}
	if hits := replay(betterLeaksCacheMaxEntries + 1); hits != 0 {
		t.Fatalf("over-capacity sequential replay hits = %d, want 0 (documented bound collapse)", hits)
	}
}

// Raw and text representations of the same detector content must share
// one memo key, and a fragment carrying both must key by its text (the
// detector's precedence), never by raw bytes the detector ignores.
func TestScanFragmentsScopedRawTextShareMemoKey(t *testing.T) {
	t.Parallel()
	scanner := newTestBetterLeaksScanner(t)
	text := strings.Repeat("r", 512)
	other := strings.Repeat("s", 512)
	scan := func(fragment LogicalFragment) {
		t.Helper()
		if _, err := scanner.scanFragments(context.Background(), "session-a", []LogicalFragment{fragment}); err != nil {
			t.Fatal(err)
		}
	}
	scan(LogicalFragment{Location: "items[0].content[0]", Kind: FragmentText, Text: text})
	scan(LogicalFragment{Location: "items[0].content[0]", Kind: FragmentText, Raw: []byte(text)})
	hits, _ := scanner.cache.stats()
	if hits != 1 {
		t.Fatalf("raw replay of text-scanned content hits = %d, want 1", hits)
	}
	both := LogicalFragment{Location: "items[0].content[0]", Kind: FragmentText, Text: text, Raw: []byte(other)}
	scan(both)
	hits, _ = scanner.cache.stats()
	if hits != 2 {
		t.Fatalf("text+raw fragment hits = %d, want 2 (keyed by text)", hits)
	}
	scan(LogicalFragment{Location: "items[0].content[0]", Kind: FragmentText, Raw: []byte(other)})
	hits, _ = scanner.cache.stats()
	if hits != 2 {
		t.Fatalf("raw-only scan of the ignored raw content hits = %d, want still 2 (miss, then memoized)", hits)
	}
}

func TestScanCallNeverScansAssistantHistory(t *testing.T) {
	t.Parallel()
	generation := memoGeneration(t)
	call := &aipapi.Call{Session: aipapi.SessionRef{AuthoritativeSessionID: "session-response"}}
	call.Items = []aipapi.Item{
		{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "streamed token=" + adapterGitHubToken}},
		},
		{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}},
		},
	}
	out, err := scanCall(context.Background(), call, nil, modeScan, DefaultScanMaxBytes, generation)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Findings) != 0 {
		t.Fatalf("assistant history produced %d findings, want 0", len(out.Findings))
	}
}
