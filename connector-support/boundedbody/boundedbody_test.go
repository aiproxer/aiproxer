package boundedbody

import (
	"errors"
	"io"
	"math"
	"testing"
)

// probeReader serves 'a' bytes up to left and records consumption, so a
// test can prove the read stopped instead of merely rejecting its result.
type probeReader struct {
	left     int64
	consumed int64
}

func (r *probeReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > r.left {
		n = r.left
	}
	for i := range p[:n] {
		p[i] = 'a'
	}
	r.left -= n
	r.consumed += n
	return int(n), nil
}

type failReader struct{ done bool }

var errProbe = errors.New("probe read failure")

func (r *failReader) Read(p []byte) (int, error) {
	if !r.done {
		r.done = true
		copy(p, "abc")
		return 3, nil
	}
	return 0, errProbe
}

func TestRead_OversizedInput_StopsAtLimitPlusOne(t *testing.T) {
	r := &probeReader{left: 1064}
	body, err := Read(r, 64)
	if !errors.Is(err, ErrTooLarge) || body != nil || r.consumed != 65 {
		t.Fatalf("Read oversized: err=%v body=%v consumed=%d, want ErrTooLarge/nil/65", err, body, r.consumed)
	}
}

func TestRead_AtLimit_Succeeds(t *testing.T) {
	r := &probeReader{left: 64}
	body, err := Read(r, 64)
	if err != nil || len(body) != 64 || r.consumed != 64 {
		t.Fatalf("Read at limit: err=%v len(body)=%d consumed=%d, want nil/64/64", err, len(body), r.consumed)
	}
}

func TestRead_UnderLimit_Succeeds(t *testing.T) {
	r := &probeReader{left: 10}
	body, err := Read(r, 64)
	if err != nil || len(body) != 10 || r.consumed != 10 {
		t.Fatalf("Read under limit: err=%v len(body)=%d consumed=%d, want nil/10/10", err, len(body), r.consumed)
	}
}

func TestRead_ReadError_Propagates(t *testing.T) {
	body, err := Read(&failReader{}, 64)
	if !errors.Is(err, errProbe) || errors.Is(err, ErrTooLarge) || body != nil {
		t.Fatalf("Read read error: err=%v body=%v, want probe error/nil", err, body)
	}
}

func TestRead_InvalidLimit_RejectedWithoutReading(t *testing.T) {
	for _, limit := range []int64{-1, math.MaxInt64} {
		r := &probeReader{left: 64}
		body, err := Read(r, limit)
		if !errors.Is(err, errInvalidLimit) || body != nil || r.consumed != 0 {
			t.Fatalf("Read limit %d: err=%v body=%v consumed=%d, want errInvalidLimit/nil/0", limit, err, body, r.consumed)
		}
	}
}
