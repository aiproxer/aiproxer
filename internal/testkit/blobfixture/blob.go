package blobfixture

import (
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// New returns a file-backed blob and a function that withdraws its source.
func New(t *testing.T, data string) (*aipapi.ContentBlob, func()) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private-fixture")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	blob, err := aipapi.NewContentBlob(source{path: path, length: int64(len(data)), hash: sha256.Sum256([]byte(data))})
	if err != nil {
		t.Fatal(err)
	}
	return blob, func() {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

type source struct {
	path   string
	length int64
	hash   [32]byte
}

func (s source) Len() int64                   { return s.length }
func (s source) SHA256() [32]byte             { return s.hash }
func (s source) Open() (io.ReadCloser, error) { return os.Open(s.path) }
