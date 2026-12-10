package spill

import "testing"

func TestLedger_DefaultLimitIsSharedAcrossConcurrentReservations(t *testing.T) {
	t.Parallel()
	const budget = 256 << 20
	ledger := NewLedger()
	start := make(chan struct{})
	admitted := make(chan bool, 2)
	for range 2 {
		go func() {
			<-start
			admitted <- ledger.reserve(budget)
		}()
	}
	close(start)
	first, second := <-admitted, <-admitted
	if first == second || ledger.reserve(1) {
		t.Fatal("exactly one reservation should claim the shared 256 MiB budget")
	}
	ledger.release(budget)
	if ledger.reserve(budget+1) || !ledger.reserve(budget) {
		t.Fatal("released budget was not reusable at the exact limit")
	}
}
