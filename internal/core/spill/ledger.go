package spill

import "sync"

const defaultLimit = 256 << 20

// Ledger bounds the total logical bytes reserved by live spill files. The
// process owns one ledger and shares it across request sessions. Its zero value
// disables spilling.
type Ledger struct {
	mu    sync.Mutex
	limit int64
	used  int64
}

// NewLedger creates a ledger with the built-in 256 MiB budget.
func NewLedger() *Ledger { return &Ledger{limit: defaultLimit} }

func (l *Ledger) reserve(n int64) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if n > l.limit-l.used {
		return false
	}
	l.used += n
	return true
}

func (l *Ledger) release(n int64) {
	l.mu.Lock()
	l.used -= n
	l.mu.Unlock()
}
