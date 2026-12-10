package runtimebundle

import coreauth "github.com/aiproxer/aiproxer/internal/core/auth"

func identityBlocksForGeneration(cand *candidateAssembly) *coreauth.BlockSet {
	if ps := cand.process.ps; ps != nil {
		return ps.IdentityBlocks
	}
	return nil
}

func (h *Host) IdentityBlocks() *coreauth.BlockSet {
	if h == nil || h.process == nil {
		return nil
	}
	return h.process.IdentityBlocks
}
