package runtimebundle

import (
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

// nativeResponsesSeamForGeneration projects the process-owned Responses
// lifecycle delegate onto the generation's frontend mount input. The delegate
// is borrowed for the host lifetime and comes only from the process snapshot,
// so a reload can neither widen nor replace the mounted seam.
func nativeResponsesSeamForGeneration(cand *candidateAssembly) aipsdk.NativeResponsesSeamCarrier {
	if cand == nil || cand.process.ps == nil || cand.process.ps.opts == nil {
		return nil
	}
	seam := cand.process.ps.opts.Production.NativeResponsesSeam
	if seam == nil {
		// Keep a typed-nil contribution a nil interface so the mount options
		// never carry a non-nil interface over a nil value.
		return nil
	}
	return httpcontract.NativeResponsesMount{NativeResponsesSeamCarrier: seam, GzipReplayBudget: cand.process.ps.nativeGzipReplayBudget}
}
