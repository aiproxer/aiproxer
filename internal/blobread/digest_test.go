package blobread_test

import (
	"crypto/sha256"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type digestSource struct {
	text              string
	claimed           [32]byte
	verified          bool
	proof             any
	readErr, closeErr error
	reads, closes     int
}

func (s *digestSource) Len() int64       { return int64(len(s.text)) }
func (s *digestSource) SHA256() [32]byte { return s.claimed }
func (s *digestSource) Open() (io.ReadCloser, error) {
	return &digestReader{Reader: strings.NewReader(s.text), source: s}, nil
}

type digestReader struct {
	*strings.Reader
	source *digestSource
}

func (r *digestReader) Read(p []byte) (int, error) {
	r.source.reads++
	if r.source.readErr != nil {
		return 0, r.source.readErr
	}
	return r.Reader.Read(p)
}
func (r *digestReader) Close() error { r.source.closes++; return r.source.closeErr }
func (r *digestReader) VerifiedDigestProof() (any, error) {
	if r.source.verified {
		return blobread.VerifiedDigestProof(r, r.source.Len(), sha256.Sum256([]byte(r.source.text))), nil
	}
	return r.source.proof, nil
}

func TestDigestOnlyReusesOwnedVerifiedProof(t *testing.T) {
	const text = "actual logical bytes"
	want := sha256.Sum256([]byte(text))
	for _, tc := range []struct {
		name              string
		source            digestSource
		wantRead, wantErr bool
	}{
		{name: "ordinary source metadata is not proof", source: digestSource{text: text}, wantRead: true},
		{name: "unrelated reader proof is not trusted", source: digestSource{text: text, proof: blobread.VerifiedDigestProof(io.NopCloser(strings.NewReader(text)), int64(len(text)), [32]byte{})}, wantRead: true},
		{name: "verified owner", source: digestSource{text: text, claimed: want, verified: true, readErr: errors.New("unexpected reread")}},
		{name: "verified proof mismatch", source: digestSource{text: text, verified: true}, wantErr: true},
		{name: "read failure", source: digestSource{text: text, readErr: errors.New("unavailable")}, wantRead: true, wantErr: true},
		{name: "verified close failure", source: digestSource{text: text, claimed: want, verified: true, closeErr: errors.New("unavailable")}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob, err := aipapi.NewContentBlob(&tc.source)
			if err != nil {
				t.Fatal(err)
			}
			got, err := blobread.Digest(blob)
			if tc.wantErr {
				if !errors.Is(err, aipapi.ErrContentBlobRead) || got != ([32]byte{}) {
					t.Fatalf("digest failure=%x %v", got, err)
				}
			} else if err != nil || got != want {
				t.Fatalf("digest=%x %v; want %x", got, err, want)
			}
			if (tc.source.reads != 0) != tc.wantRead || tc.source.closes != 1 {
				t.Fatalf("reads=%d closes=%d", tc.source.reads, tc.source.closes)
			}
		})
	}
}
