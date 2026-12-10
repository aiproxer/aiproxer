package blobread

import (
	"crypto/sha256"
	"io"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type digestProof struct {
	reader io.ReadCloser
	size   int64
	sum    [32]byte
}

// VerifiedDigestProof binds evidence from immutable storage to its exact reader.
func VerifiedDigestProof(reader io.ReadCloser, size int64, sum [32]byte) any {
	return digestProof{reader: reader, size: size, sum: sum}
}

// Digest returns SHA-256 of the actual logical bytes. Verified immutable
// storage can prove a live extent without reading it again. Other sources
// must be read to completion; their supplied digest alone is not evidence.
func Digest(blob *aipapi.ContentBlob) (sum [32]byte, err error) {
	r, err := blob.Open()
	if err != nil {
		return sum, err
	}
	defer func() {
		if closeErr := r.Close(); err == nil && closeErr != nil {
			sum, err = [32]byte{}, closeErr
		}
	}()
	if source, ok := r.(interface {
		VerifiedDigestProof() (any, error)
		IsBackingReader(io.ReadCloser) bool
	}); ok {
		proof, err := source.VerifiedDigestProof()
		if err != nil {
			return sum, err
		}
		if verified, ok := proof.(digestProof); ok && source.IsBackingReader(verified.reader) {
			if verified.size != blob.Len() || verified.sum != blob.SHA256() {
				return sum, aipapi.ErrContentBlobRead
			}
			return verified.sum, nil
		}
	}
	h := sha256.New()
	if err := walkReader(r, blob.Len(), func(p []byte) error { _, err := h.Write(p); return err }); err != nil {
		return sum, err
	}
	h.Sum(sum[:0])
	return sum, nil
}

// DigestText avoids payload-sized conversions when hashing inline text.
func DigestText(text string) [32]byte {
	h := sha256.New()
	var buf [512]byte
	for len(text) > 0 {
		n := copy(buf[:], text)
		_, _ = h.Write(buf[:n])
		text = text[n:]
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}
