package runtimebundle

func task41Probe(ps *ProcessServices) *task41QueueProbe {
	if ps == nil || ps.controlPlane == nil || ps.controlPlane.optionalUsage == nil {
		return nil
	}
	owned := ps.controlPlane.optionalUsage
	return &task41QueueProbe{identity: owned, offer: owned.Offer, join: owned.Drain}
}
