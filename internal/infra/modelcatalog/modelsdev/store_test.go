package modelsdev_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/modelcatalog"
	"github.com/aiproxer/aiproxer/internal/infra/modelcatalog/modelsdev"
)

func TestFileSnapshotStore_roundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.json")
	raw := []byte(`{"p":{"id":"p","models":[{"id":"m","tool_call":true}]}}`)
	s0, err := modelsdev.ParseSnapshot(raw, time.Unix(1700000000, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	store := modelsdev.NewFileSnapshotStore(path)
	if err := store.Save(context.Background(), s0); err != nil {
		t.Fatal(err)
	}
	store2 := modelsdev.NewFileSnapshotStore(path)
	s1, err := store2.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s1, s0) {
		t.Fatalf("loaded snapshot differs: got %+v want %+v", s1, s0)
	}
	if !s1.FetchedAt.Equal(s0.FetchedAt) {
		t.Fatalf("fetched_at: got %v want %v", s1.FetchedAt, s0.FetchedAt)
	}
	f, ok := s1.Index.FactsByCatalogModelID("p/m")
	if !ok || f.Tools != modelcatalog.CapabilitySupported {
		t.Fatalf("index round-trip: ok=%v facts=%+v", ok, f)
	}
}

func TestFileSnapshotStore_rejectCorrupt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(path, []byte(`not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	store := modelsdev.NewFileSnapshotStore(path)
	_, err := store.Load(context.Background())
	if err == nil {
		t.Fatal("expected error for corrupt file")
	}
}

func TestFileSnapshotStore_missingFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "nope.json")
	store := modelsdev.NewFileSnapshotStore(path)
	_, err := store.Load(context.Background())
	if err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestFileSnapshotStore_rejectHashMismatch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "tamper.json")
	raw := []byte(`{"p":{"id":"p","models":[{"id":"m"}]}}`)
	snap, err := modelsdev.ParseSnapshot(raw, time.Unix(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if err := modelsdev.NewFileSnapshotStore(path).Save(context.Background(), snap); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	invalid := []byte(`{"p":{"models":{}}}`)
	invalidSum := sha256.Sum256(invalid)
	invalidHash := hex.EncodeToString(invalidSum[:])
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
		want   string
	}{
		{"hash", func(env map[string]any) { env["content_hash"] = "wrong" }, "content hash mismatch"},
		{"missing hash", func(env map[string]any) { env["content_hash"] = "" }, "content hash mismatch"},
		{"generation", func(env map[string]any) { env["generation"] = "wrong" }, "parsed snapshot metadata mismatch"},
		{"payload", func(env map[string]any) {
			env["payload_b64"] = base64.StdEncoding.EncodeToString([]byte(`{"p":{"id":"p","models":[{"id":"n"}]}}`))
		}, "content hash mismatch"},
		{"verified invalid catalog", func(env map[string]any) {
			env["payload_b64"] = base64.StdEncoding.EncodeToString(invalid)
			env["content_hash"], env["generation"] = invalidHash, invalidHash
		}, "modelsdev cache parse:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var env map[string]any
			if err := json.Unmarshal(b, &env); err != nil {
				t.Fatal(err)
			}
			tc.mutate(env)
			encoded, err := json.Marshal(env)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, encoded, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err = modelsdev.NewFileSnapshotStore(path).Load(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}
