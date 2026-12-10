package leglifecycle

// HasSessionBlockEntry conservatively reports any block row, even an expired
// one, without sampling the clock or deleting state. It is not an admission check.
func (c *Coordinator) HasSessionBlockEntry(id string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.effectiveSessionBlocks {
		if key.ALegID == id {
			return true
		}
	}
	return false
}
