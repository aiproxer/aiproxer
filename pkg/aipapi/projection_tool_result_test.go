package aipapi

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
)

type rawResultSource struct {
	length int64
	digest [32]byte
	open   func() (io.ReadCloser, error)
}

func (s rawResultSource) Len() int64                   { return s.length }
func (s rawResultSource) SHA256() [32]byte             { return s.digest }
func (s rawResultSource) Open() (io.ReadCloser, error) { return s.open() }

type rawResultReader struct {
	io.Reader
	bytes, closes int
	closeErr      error
}

func (r *rawResultReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.bytes += n
	return n, err
}

func (r *rawResultReader) Close() error {
	r.closes++
	return r.closeErr
}

func TestRawToolResultOutput_BaselineBytes(t *testing.T) {
	for _, tc := range []struct{ name, raw, want string }{
		{"empty", "", ""},
		{"null", " \tnull\r\n", ""},
		{"quoted", " \"a\\n\\\"雪\" ", "a\n\"雪"},
		{"empty-string", `""`, ""},
		{"number", " 1.20e+3 ", " 1.20e+3 "},
		{"bool", "false", "false"},
		{"whitespace", " \t\r\n", " \t\r\n"},
		{"malformed-string", `"unfinished\`, `"unfinished\`},
		{"unicode-whitespace", "\u2002{}", "\u2002{}"},
		{"non-json-whitespace", "\v[]", "\v[]"},
		{"late-object", strings.Repeat(" ", 4096) + "{}", strings.Repeat(" ", 4096) + "{}"},
		{"long-quoted", `"` + strings.Repeat("a", 5000) + `\n"`, strings.Repeat("a", 5000) + "\n"},
		{"object", " \t{\"x\":\"雪\\u003c\"}\r\n", " \t{\"x\":\"雪\\u003c\"}\r\n"},
		{"array", "[ 1,\"x\" ]", "[ 1,\"x\" ]"},
		{"malformed-object", "{\"x\":1,} trailing", "{\"x\":1,} trailing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, spilled := range []bool{false, true} {
				var blob *ContentBlob
				var reader *rawResultReader
				opens := 0
				inline := []byte(tc.raw)
				if spilled {
					var err error
					blob, err = NewContentBlob(rawResultSource{length: int64(len(tc.raw)), open: func() (io.ReadCloser, error) {
						opens++
						reader = &rawResultReader{Reader: iotest.OneByteReader(strings.NewReader(tc.raw))}
						return reader, nil
					}})
					if err != nil {
						t.Fatal(err)
					}
					inline = nil
				}
				out, handle, err := rawToolResultOutput(inline, blob)
				if err != nil {
					t.Fatal(err)
				}
				if spilled && (opens != 1 || reader.closes != 1 || reader.bytes != len(tc.raw)) {
					t.Fatalf("conversion opens=%d closes=%d bytes=%d", opens, reader.closes, reader.bytes)
				}
				result := ToolResultItem{Output: out, OutputBlob: handle}
				r, err := result.OpenOutput()
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(r)
				closeErr := r.Close()
				if err != nil || closeErr != nil || string(data) != tc.want {
					t.Fatalf("spilled=%v output=%q want=%q read=%v close=%v", spilled, data, tc.want, err, closeErr)
				}
			}
		})
	}
}

func TestRawToolResultOutput_VerifiesBeforePublishing(t *testing.T) {
	private := errors.New("private /storage/path secret payload")
	data := "{" + strings.Repeat(" ", 8192) + "}"
	for _, tc := range []struct {
		name              string
		length            int64
		reader            io.Reader
		openErr, closeErr error
	}{
		{name: "open", length: int64(len(data)), openErr: private},
		{name: "late-read", length: int64(len(data)), reader: io.MultiReader(strings.NewReader(data[:5000]), iotest.ErrReader(private))},
		{name: "full-probe-error", length: 4096, reader: iotest.DataErrReader(io.MultiReader(strings.NewReader(data[:4096]), iotest.ErrReader(private)))},
		{name: "short", length: int64(len(data) + 1), reader: strings.NewReader(data)},
		{name: "extra", length: int64(len(data) - 1), reader: strings.NewReader(data + "overflow")},
		{name: "close", length: int64(len(data)), reader: strings.NewReader(data), closeErr: private},
		{name: "fallback-late-read", length: 8192, reader: io.MultiReader(strings.NewReader(strings.Repeat(" ", 5000)), iotest.ErrReader(private))},
		{name: "fallback-extra", length: 1, reader: strings.NewReader("null")},
		{name: "fallback-close", length: 4, reader: strings.NewReader("null"), closeErr: private},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &rawResultReader{Reader: tc.reader, closeErr: tc.closeErr}
			opens := 0
			blob, err := NewContentBlob(rawResultSource{length: tc.length, open: func() (io.ReadCloser, error) {
				opens++
				if tc.openErr != nil {
					return nil, tc.openErr
				}
				return reader, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			out, handle, err := rawToolResultOutput(nil, blob)
			if out != "" || handle != nil || !errors.Is(err, ErrContentBlobRead) || err.Error() != "Part.Content: "+ErrContentBlobRead.Error() {
				t.Fatalf("failure published output=%q blob=%v err=%v", out, handle, err)
			}
			wantCloses := 1
			if tc.openErr != nil {
				wantCloses = 0
			}
			if opens != 1 || reader.closes != wantCloses || int64(reader.bytes) > tc.length+1 {
				t.Fatalf("opens=%d closes=%d bytes=%d declared=%d", opens, reader.closes, reader.bytes, tc.length)
			}
		})
	}
}

func TestRawToolResultOutput_BorrowsOnlyEligibleVerifiedBlob(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		borrow    bool
	}{
		{"object", `{"x":"雪\\u003c"}`, true},
		{"array", " \t\r\n[] ", true},
		{"malformed", "[unfinished", true},
		{"probe-last-byte", strings.Repeat(" ", 4095) + "{}", true},
		{"probe-too-late", strings.Repeat(" ", 4096) + "{}", false},
		{"unicode-whitespace", "\u2002{}", false},
		{"ascii-non-json-whitespace", "\v[]", false},
		{"32KiB", "[\"" + strings.Repeat("x", (32<<10)-4) + "\"]", true},
		{"1MiB", "[\"" + strings.Repeat("x", (1<<20)-4) + "\"]", true},
		{"5MiB", "[\"" + strings.Repeat("x", (5<<20)-4) + "\"]", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens := 0
			var reader *rawResultReader
			blob, err := NewContentBlob(rawResultSource{length: int64(len(tc.raw)), open: func() (io.ReadCloser, error) {
				opens++
				reader = &rawResultReader{Reader: iotest.DataErrReader(strings.NewReader(tc.raw))}
				return reader, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			for attempt := 1; attempt <= 2; attempt++ {
				out, handle, err := rawToolResultOutput(nil, blob)
				if err != nil {
					t.Fatal(err)
				}
				if tc.borrow {
					if out != "" || handle != blob {
						t.Fatalf("eligible output must share immutable handle, inline length=%d shared=%v", len(out), handle == blob)
					}
				} else if out != tc.raw || handle != nil {
					t.Fatal("noneligible output must retain materialized baseline bytes")
				}
				if opens != attempt || reader.closes != 1 || reader.bytes != len(tc.raw) {
					t.Fatalf("opens=%d closes=%d bytes=%d", opens, reader.closes, reader.bytes)
				}
			}
		})
	}
}

func BenchmarkRawToolResultOutput(b *testing.B) {
	for _, size := range []int{32 << 10, 1 << 20, 5 << 20} {
		for _, kind := range []string{"object", "inline", "quoted", "long-whitespace"} {
			b.Run(fmt.Sprintf("%s/%d", kind, size), func(b *testing.B) {
				raw := `{"data":"` + strings.Repeat("x", size-11) + `"}`
				want := raw
				if kind == "quoted" {
					want = strings.Repeat("x", size-2)
					raw = `"` + want + `"`
				}
				if kind == "long-whitespace" {
					raw = strings.Repeat(" ", 4096) + `{"data":"` + strings.Repeat("x", size-4096-11) + `"}`
					want = raw
				}
				path := filepath.Join(b.TempDir(), "raw.json")
				if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
					b.Fatal(err)
				}
				digest := sha256.Sum256([]byte(raw))
				b.Logf("fixture length=%d sha256=%x storage=plain-file", len(raw), digest)
				blob, err := NewContentBlob(rawResultSource{length: int64(len(raw)), digest: digest, open: func() (io.ReadCloser, error) { return os.Open(path) }})
				if err != nil {
					b.Fatal(err)
				}
				var inline []byte
				if kind == "inline" {
					inline = []byte(raw)
					blob = nil
				}
				out, handle, err := rawToolResultOutput(inline, blob)
				if err != nil {
					b.Fatal(err)
				}
				r, err := (ToolResultItem{Output: out, OutputBlob: handle}).OpenOutput()
				if err != nil {
					b.Fatal(err)
				}
				got, err := io.ReadAll(r)
				closeErr := r.Close()
				if err != nil || closeErr != nil || string(got) != want {
					b.Fatal("incorrect benchmark output", err, closeErr)
				}
				b.ReportAllocs()
				b.SetBytes(int64(len(raw)))
				for b.Loop() {
					out, handle, err = rawToolResultOutput(inline, blob)
					if err != nil {
						b.Fatal(err)
					}
					if (ToolResultItem{Output: out, OutputBlob: handle}).OutputLen() != int64(len(want)) {
						b.Fatal("incorrect output length")
					}
				}
				runtime.KeepAlive(out)
				runtime.KeepAlive(handle)
			})
		}
	}
}
