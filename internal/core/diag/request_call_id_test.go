package diag

import "testing"

func TestRequestCallID_EntropyAndExplicitID(t *testing.T) {
	t.Parallel()
	var reads int
	entropy := func() [8]byte {
		reads++
		return [8]byte{1, 2, 3, 4, 5, 6, 7, byte(reads)}
	}
	for _, explicit := range []string{"client-id", " client-id \t"} {
		if got := requestCallID(explicit, entropy); got != "client-id" || reads != 0 {
			t.Fatalf("explicit ID = %q, entropy reads = %d", got, reads)
		}
	}
	for i, want := range []string{"call_0102030405060701", "call_0102030405060702"} {
		if got := requestCallID(" \t", entropy); got != want || reads != i+1 {
			t.Fatalf("fallback ID = %q, entropy reads = %d, want %q and %d", got, reads, want, i+1)
		}
	}
}
