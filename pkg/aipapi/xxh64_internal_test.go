package aipapi

import "testing"

func TestXXH64StreamingMatchesOneShot(t *testing.T) {
	data := make([]byte, 8192)
	state := uint64(0x2545F4914F6CDD1D)
	for i := range data {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		data[i] = byte(state >> 32)
	}
	lengths := []int{0, 1, 3, 4, 7, 8, 9, 15, 16, 31, 32, 33, 63, 64, 65, 100, 255, 256, 1000, 4099, 8192}
	for _, seed := range []uint64{0, groupIDHashSeed, 42} {
		for _, n := range lengths {
			want := xxh64(data[:n], seed)
			// Whole-buffer write, byte-at-a-time, and irregular chunks
			// must all agree with the one-shot digest.
			whole := newXXH64(seed)
			_, _ = whole.Write(data[:n])
			if got := whole.Sum64(); got != want {
				t.Fatalf("seed=%d n=%d whole: got %x want %x", seed, n, got, want)
			}
			chunked := newXXH64(seed)
			step := 7
			for off := 0; off < n; {
				end := off + step
				if end > n {
					end = n
				}
				_, _ = chunked.Write(data[off:end])
				off = end
				step = step*2 + 1
				if step > 65 {
					step = 1
				}
			}
			if got := chunked.Sum64(); got != want {
				t.Fatalf("seed=%d n=%d chunked: got %x want %x", seed, n, got, want)
			}
			if n <= 300 {
				slow := newXXH64(seed)
				for _, b := range data[:n] {
					_, _ = slow.Write([]byte{b})
				}
				if got := slow.Sum64(); got != want {
					t.Fatalf("seed=%d n=%d bytewise: got %x want %x", seed, n, got, want)
				}
				// Sum64 must be repeatable.
				if got := slow.Sum64(); got != want {
					t.Fatalf("seed=%d n=%d repeat Sum64: got %x want %x", seed, n, got, want)
				}
			}
		}
	}
}
