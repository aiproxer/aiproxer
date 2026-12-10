package spill

import (
	"bytes"
	"io"
	"testing"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func BenchmarkSlabStoreRead(b *testing.B) {
	for _, size := range []int64{Threshold, 1 << 20, 4 << 20} {
		b.Run(sizeName(size), func(b *testing.B) {
			payload := bytes.Repeat([]byte("x"), int(size))
			ledger := NewLedger()
			b.SetBytes(size)
			b.ReportAllocs()
			for b.Loop() {
				// A fresh session per iteration models one request releasing its
				// slabs to the pool; the pool, not the collector, serves the next.
				s := NewSession(ledger, nil)
				src, err := s.Store(bytes.NewReader(payload), size)
				if err != nil || src == nil {
					b.Fatalf("store: src=%v err=%v", src, err)
				}
				r, err := src.Open()
				if err != nil {
					b.Fatal(err)
				}
				if _, err := io.Copy(io.Discard, r); err != nil {
					b.Fatal(err)
				}
				if err := r.Close(); err != nil {
					b.Fatal(err)
				}
				s.Close()
			}
		})
	}
}

func BenchmarkSlabBorrowedText(b *testing.B) {
	payload := bytes.Repeat([]byte("x"), 1<<20)
	ledger := NewLedger()
	s := NewSession(ledger, nil)
	b.Cleanup(s.Close)
	src, err := s.Store(bytes.NewReader(payload), int64(len(payload)))
	if err != nil || src == nil {
		b.Fatalf("store: src=%v err=%v", src, err)
	}
	blob, err := aipapi.NewContentBlob(src)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		if err := blobread.WithText(blob, 1<<20, func(string, []byte) error { return nil }); err != nil {
			b.Fatal(err)
		}
	}
}

func sizeName(n int64) string {
	switch n {
	case Threshold:
		return "64KiB"
	case 1 << 20:
		return "1MiB"
	default:
		return "4MiB"
	}
}
