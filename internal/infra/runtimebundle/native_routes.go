package runtimebundle

import httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"

// nativeRoutesForGeneration projects the process-owned native route snapshot.
// The handlers are borrowed for the host lifetime; the slice is cloned so a
// caller cannot widen the mounted surface after build.
func nativeRoutesForGeneration(cand *candidateAssembly) []httpcontract.NativeRoute {
	if cand == nil || cand.process.ps == nil || cand.process.ps.opts == nil {
		return nil
	}
	return httpcontract.CloneNativeRoutes(cand.process.ps.opts.Production.NativeRoutes)
}
