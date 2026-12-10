package compactiondetect

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/compactionfacts"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func interiorTailCalls() (aipapi.Call, aipapi.Call) {
	prev := itemCall(bigText(112000), "tail-one", "tail-two")
	cur := itemCall("new summary", "a", "b", "c", "d", "e", "f", "g", "h", "tail-one", "tail-two", "i", "j", "k", "l")
	return prev, cur
}

func TestBoundedHistoryUsesInteriorAndCurrentPrior(t *testing.T) {
	prev, cur := interiorTailCalls()
	for _, priorBeforePreview := range []bool{false, true} {
		t.Run(map[bool]string{false: "prior changes after preview", true: "prior already present"}[priorBeforePreview], func(t *testing.T) {
			d, exact := testDetector(t), testDetector(t)
			openPrior := func(c aipapi.Call) {
				d.RequestOpened(reqMeta("prior"), c)
				exact.RequestOpenedFacts(reqMeta("prior"), compactionfacts.ExtractFactsFromCall(c))
			}
			if priorBeforePreview {
				openPrior(prev)
			}
			p, open := d.PreviewRequestWithReuse(reqMeta("current"), cur)
			f := compactionfacts.ExtractFactsFromCall(cur)
			require.Equal(t, exact.PreviewRequestFacts(reqMeta("current"), f), p)
			if !priorBeforePreview {
				openPrior(prev)
			}
			want := exact.RequestOpenedFacts(reqMeta("current"), f)
			require.Len(t, want, 1, "previous tail must match only in interior")
			require.Equal(t, want, open(reqMeta("current"), cur))
			require.Equal(t, exact.legs["a-leg-1"].lastFP, d.legs["a-leg-1"].lastFP)
		})
	}
}

func TestBoundedHistoryRechecksPriorAfterMaterialization(t *testing.T) {
	d := testDetector(t)
	prev, cur := interiorTailCalls()
	d.RequestOpened(reqMeta("prior"), prev)
	f := compactionfacts.ExtractFactsFromCall(cur)
	hashes := f.ItemHashes
	f.ItemHashes = nil
	called := false
	events := d.requestOpenedFacts(legScope{}, reqMeta("current"), f, func() [][32]byte {
		called = true
		// A different request installs a new baseline while completion runs.
		d.RequestOpenedFacts(reqMeta("replacement"), compactionfacts.ExtractFactsFromCall(itemCall("small replacement")))
		return hashes
	})
	require.True(t, called)
	require.Empty(t, events)
}

func TestBoundedHistorySkipsInteriorWhenReductionImpossible(t *testing.T) {
	d := testDetector(t)
	prev, cur := interiorTailCalls()
	d.RequestOpened(reqMeta("prior"), cur)
	f := compactionfacts.ExtractFactsFromCall(prev)
	f.ItemHashes = nil
	never := func() [][32]byte { t.Fatal("non-shrinking request must not materialize interior"); return nil }
	d.previewRequestFacts(legScope{}, reqMeta("current"), f, never)
	d.requestOpenedFacts(legScope{}, reqMeta("current"), f, never)
}
