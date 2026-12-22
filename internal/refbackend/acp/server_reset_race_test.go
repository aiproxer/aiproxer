package acp

import (
	"sync"
	"testing"
)

func TestEmuSession_CancelAfterConcurrentResetStillClosesCurrentChannel(t *testing.T) {
	for i := 0; i < 5000; i++ {
		s := &emuSession{}
		s.resetForPrompt()
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			s.setCancelled()
		}()
		go func() {
			defer wg.Done()
			<-start
			s.resetForPrompt()
		}()
		close(start)
		wg.Wait()
		// Whatever prompt incarnation survived the race, one fresh cancel must
		// close its current cancellation channel.
		s.setCancelled()
		s.mu.Lock()
		ch := s.cancelCh
		s.mu.Unlock()
		select {
		case <-ch:
		default:
			t.Fatalf("iteration %d: cancelled=true but current cancel channel was not closed", i)
		}
	}
}
