package canonicaljson_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// readAtFixture exposes independent range reads, like a production spill extent.
type readAtFixture string

func (s readAtFixture) Len() int64       { return int64(len(s)) }
func (s readAtFixture) SHA256() [32]byte { return sha256.Sum256([]byte(s)) }
func (s readAtFixture) Open() (io.ReadCloser, error) {
	// strings.Reader provides independent range reads without copying the payload.
	return readAtReader{Reader: strings.NewReader(string(s))}, nil
}

type readAtReader struct{ *strings.Reader }

func (readAtReader) Close() error { return nil }

func readAtBlob(tb testing.TB, raw string) *aipapi.ContentBlob {
	tb.Helper()
	blob, err := aipapi.NewContentBlob(readAtFixture(raw))
	if err != nil {
		tb.Fatal(err)
	}
	return blob
}

// countingSource exposes independent range reads while recording every access,
// so a test can prove a valid document is streamed once instead of materialized
// or rescanned.
type countingSource struct {
	data    string
	Opens   int
	Reads   int64
	Bytes   int64
	MaxRead int
}

func (s *countingSource) Len() int64       { return int64(len(s.data)) }
func (s *countingSource) SHA256() [32]byte { return sha256.Sum256([]byte(s.data)) }
func (s *countingSource) Open() (io.ReadCloser, error) {
	s.Opens++
	return &countingReader{Reader: strings.NewReader(s.data), source: s}, nil
}

func (s *countingSource) record(n int) {
	s.Reads++
	s.Bytes += int64(n)
	if n > s.MaxRead {
		s.MaxRead = n
	}
}

type countingReader struct {
	*strings.Reader
	source *countingSource
}

func (r *countingReader) Close() error { return nil }
func (r *countingReader) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.Reader.ReadAt(p, off)
	r.source.record(n)
	return n, err
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.source.record(n)
	return n, err
}

// quotaSource fails once a reader has consumed its byte budget. The budget spans
// opens so a materializing fallback cannot hide the failure behind a fresh read.
type quotaSource struct {
	data   string
	budget int64
	served int64
}

func (s *quotaSource) Len() int64       { return int64(len(s.data)) }
func (s *quotaSource) SHA256() [32]byte { return sha256.Sum256([]byte(s.data)) }
func (s *quotaSource) Open() (io.ReadCloser, error) {
	return &quotaReader{Reader: strings.NewReader(s.data), source: s}, nil
}

type quotaReader struct {
	*strings.Reader
	source *quotaSource
}

func (r *quotaReader) Close() error { return nil }
func (r *quotaReader) ReadAt(p []byte, off int64) (int, error) {
	if err := r.source.spend(len(p)); err != nil {
		return 0, err
	}
	return r.Reader.ReadAt(p, off)
}

func (r *quotaReader) Read(p []byte) (int, error) {
	if err := r.source.spend(len(p)); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func (s *quotaSource) spend(n int) error {
	if s.served+int64(n) > s.budget {
		return errors.New("fixture quota exhausted")
	}
	s.served += int64(n)
	return nil
}

type failingRangeSource string

func (s failingRangeSource) Len() int64       { return int64(len(s)) }
func (s failingRangeSource) SHA256() [32]byte { return sha256.Sum256([]byte(s)) }
func (s failingRangeSource) Open() (io.ReadCloser, error) {
	return &failingRangeReader{Reader: strings.NewReader(string(s))}, nil
}

type failingRangeReader struct {
	*strings.Reader
	reads int
}

func (r *failingRangeReader) Close() error { return nil }
func (r *failingRangeReader) ReadAt(p []byte, off int64) (int, error) {
	r.reads++
	if r.reads == 2 {
		return 0, errors.New("fixture range failure")
	}
	return r.Reader.ReadAt(p, off)
}

func TestSortedJSONBlobDoesNotMaskRangeReadFailure(t *testing.T) {
	blob, err := aipapi.NewContentBlob(failingRangeSource(`{"key":"value"}`))
	if err != nil {
		t.Fatal(err)
	}
	err = canonicaljson.WithSortedJSONBlob(blob, func(write func(io.Writer, bool) error) error {
		t.Fatal("failed content reached the canonical writer")
		return nil
	})
	if !errors.Is(err, aipapi.ErrContentBlobRead) {
		t.Fatalf("expected content read error, got %v", err)
	}
}

func TestSortedJSONBlobVerifiesDeclaredExtentAfterRoot(t *testing.T) {
	raw := `{"key":"value"}` + strings.Repeat(" ", 12<<10)
	for _, tc := range []struct {
		name string
		size int
	}{
		{"complete extent", len(raw)},
		{"truncated trailing whitespace", 8 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &countingSource{data: raw}
			blob, err := aipapi.NewContentBlob(source)
			if err != nil {
				t.Fatal(err)
			}
			source.data = raw[:tc.size]
			var out bytes.Buffer
			visited := false
			err = canonicaljson.WithSortedJSONBlob(blob, func(write func(io.Writer, bool) error) error {
				visited = true
				return write(&out, false)
			})
			if tc.size != len(raw) {
				if !errors.Is(err, aipapi.ErrContentBlobRead) || visited {
					t.Fatalf("truncated extent: err=%v, visited=%v", err, visited)
				}
				return
			}
			if err != nil || out.String() != `{"key":"value"}` {
				t.Fatalf("complete extent: got %q, err=%v", out.String(), err)
			}
		})
	}
}

func repeatedArray(elem string, count int) string {
	var b strings.Builder
	b.Grow(count * (len(elem) + 1))
	b.WriteByte('[')
	for i := 0; i < count; i++ {
		if i != 0 {
			b.WriteByte(',')
		}
		b.WriteString(elem)
	}
	b.WriteByte(']')
	return b.String()
}

func wideObject(keys int) string {
	value := strings.Repeat("v", 256)
	var b strings.Builder
	b.Grow(keys * (len(value) + 16))
	b.WriteByte('{')
	for i := 0; i < keys; i++ {
		if i != 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"k%05d":"%s"`, i, value)
	}
	b.WriteByte('}')
	return b.String()
}

func smallObjectArray(count int) string {
	var b strings.Builder
	b.Grow(count * 28)
	b.WriteByte('[')
	for i := 0; i < count; i++ {
		if i != 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"a":1,"b":"x","c":true}`)
	}
	b.WriteByte(']')
	return b.String()
}

func deepArrays(depth int) string {
	return strings.Repeat("[", depth) + `{"b":2,"a":1}` + strings.Repeat("]", depth)
}

func nestedObjects(depth int) string {
	return strings.Repeat(`{"a":`, depth) + `[1,{"b":2}]` + strings.Repeat("}", depth)
}

// compactWideObject is the F4 shape: 100,000 members in about 1.1 MB.
func compactWideObject(keys int) string {
	var b strings.Builder
	b.Grow(keys*11 + 2)
	b.WriteByte('{')
	for i := 0; i < keys; i++ {
		if i != 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"k%04d":""`, i)
	}
	b.WriteByte('}')
	return b.String()
}

func objectChain(depth int, leaf string) string {
	return strings.Repeat(`{"a":`, depth) + leaf + strings.Repeat("}", depth)
}

func alternatingChain(depth int, leaf string) string {
	return strings.Repeat(`{"a":[`, depth) + leaf + strings.Repeat(`]}`, depth)
}

func nestedWideObjects(children, keys int) string {
	var b strings.Builder
	b.WriteByte('{')
	for c := 0; c < children; c++ {
		if c != 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"c%03d":{`, c)
		for k := 0; k < keys; k++ {
			if k != 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `"k%04d":%d`, k, k)
		}
		b.WriteByte('}')
	}
	b.WriteByte('}')
	return b.String()
}

// TestSortedJSONBlobBoundedAllocations pins the R3.3 bound: payload-sized
// documents must not allocate in proportion to their bytes or token count.
// Sorting one object's members needs only that object's names and spans, so a
// wide object carries a structural budget proportional to its key count.
func TestSortedJSONBlobBoundedAllocations(t *testing.T) {
	const (
		fixed    = 128 << 10 // plan buffers, two scans, scanner state
		wideKeys = 4_000
	)
	cases := []struct {
		name   string
		raw    string
		budget uint64
	}{
		// Previously 12.5 MB and 100k allocations as one plan node per token.
		{name: "numeric array 100k", raw: repeatedArray("1", 100_000), budget: fixed},
		{name: "escaped string array 20k", raw: repeatedArray(`"a\tb\u00e9<&"`, 20_000), budget: fixed},
		{name: "object array 20k", raw: smallObjectArray(20_000), budget: fixed},
		{name: "wide object 4k keys", raw: wideObject(wideKeys), budget: fixed + wideKeys*96},
		// These shapes used to exceed the index envelope and materialize the document.
		{name: "deep arrays 256", raw: deepArrays(256), budget: fixed},
		// Deferred object and array indexes retain only ranges; legal chains beyond
		// the former 128-level envelope stream in one pass.
		{name: "nested objects 31", raw: nestedObjects(31), budget: 320 << 10},
		{name: "mixed nested containers", raw: strings.Repeat(`{"x":[`, 31) + `0` + strings.Repeat(`]}`, 31), budget: 512 << 10},
		{name: "deep object with large scalar", raw: strings.Repeat(`{"key":`, 48) + `"` + strings.Repeat("a", 1<<20) + `"` + strings.Repeat("}", 48), budget: 1 << 20},
		{name: "nested objects 160", raw: nestedObjects(160), budget: 256 << 10},
		{name: "object chain 300", raw: objectChain(300, `"leaf"`), budget: 320 << 10},
		{name: "object chain 300 large leaf", raw: objectChain(300, `"`+strings.Repeat("l", 64<<10)+`"`), budget: 512 << 10},
		{name: "alternating chain 300", raw: alternatingChain(300, `"leaf"`), budget: 384 << 10},
		{name: "alternating chain 300 large leaf", raw: alternatingChain(300, `"`+strings.Repeat("l", 64<<10)+`"`), budget: 640 << 10},
		{name: "object chain 2000", raw: objectChain(2000, `"leaf"`), budget: 2 << 20},
		{name: "nested wide objects 200x500", raw: nestedWideObjects(200, 500), budget: 4 << 20},
		{name: "invalid utf8 string 1m", raw: `["` + strings.Repeat("\xff\xfe", 1<<19) + `"]`, budget: fixed},
		{name: "trailing data after 100k array", raw: repeatedArray("1", 100_000) + " trailing data", budget: fixed},
		{name: "elements beyond index limit", raw: repeatedArray("1", 150_000), budget: fixed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			blob := readAtBlob(t, tc.raw)
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			err := canonicaljson.WithSortedJSONBlob(blob, func(write func(io.Writer, bool) error) error {
				return write(io.Discard, false)
			})
			runtime.ReadMemStats(&after)
			if err != nil {
				t.Fatalf("streamed write: %v", err)
			}
			allocated := after.TotalAlloc - before.TotalAlloc
			t.Logf("document %d bytes allocated %d bytes", len(tc.raw), allocated)
			if allocated > tc.budget {
				t.Fatalf("identity allocated %d bytes for %d-byte document; want <= %d", allocated, len(tc.raw), tc.budget)
			}
		})
	}
}

// TestSortedJSONBlobMatchesLegacyDigestInput covers the shapes that used to take
// the materializing fallback and the encoding corners of the streaming decoder.
func TestSortedJSONBlobMatchesLegacyDigestInput(t *testing.T) {
	for _, raw := range []string{
		repeatedArray("1", 100_000),
		repeatedArray(`"a\tb\u00e9<&"`, 2_000),
		smallObjectArray(2_000),
		wideObject(64),
		deepArrays(256),
		nestedObjects(31),
		nestedObjects(96),
		nestedObjects(160),
		`["` + strings.Repeat("\xff\xfe", 1<<10) + `"]`,
		repeatedArray("1", 100_000) + " trailing data",
		`{"b":2,"a":1} trailing input`,
		`{"dup":"old","\u0064up":"new","":"empty key"}`,
		"{\"\xff\":1,\"\xfe\":2,\"a\":{\"x\":1},\"a\":2,\"b\":{\"y\":[1,{\"z\":0,\"z\":1}]}}",
		`{"\u0000key\\\""` + `:"value","\ud800":"lone surrogate key"}`,
		`{"a":1}{"b":2}`,
		`[1.0,1e+0,-0,-0.01E+03,true,false,null,"\ud800\udc00\ud800x\udc00\b\f\n\r\t\"\\\/\u0000\u2028\u2029<>&é"]`,
		`{"z":{"y":{"x":[1,{"b":2,"a":1}]}},"a":[],"m":[{"n":[[],{}]}]}`,
		`{"nested":[[{"k":"v"},[[1,2,3]]],{"a":{"b":{"c":1}}}]}`,
		`123`,
		`"scalar string"`,
		objectChain(200, `"beyond the former envelope"`),
		alternatingChain(200, `{"z":0,"z":1,"a":[1,{"b":"\u00e9"}]}`),
		strings.Repeat(`{"a":`, 140) + `[{"z":0,"z":1},[],{},null,"\ud800"]` + strings.Repeat(`}`, 140),
		alternatingChain(140, `["`+strings.Repeat("\xff\xfe", 16)+`","a\tb\u00e9<&"]`),
		objectChain(130, compactWideObject(500)),
		`{"a":[1,2],"a":{"b":[3]},"a":[4]}`,
		`{"a":{"x":{"y":[1,2,3]}},"a":[{"b":2}]}`,
		`{"big":` + repeatedArray(`{"k":"v"}`, 100) + `,"a":[[],[{}],null]}`,
		`{"nested":` + repeatedArray(repeatedArray("0", 5), 20) + `}`,
		`null`,
		`{}`,
	} {
		want, err := canonicaljson.SortedJSON([]byte(raw))
		if err != nil {
			t.Fatalf("legacy decode of %d-byte fixture: %v", len(raw), err)
		}
		wantQuoted, err := json.Marshal(string(want))
		if err != nil {
			t.Fatal(err)
		}
		blob := readAtBlob(t, raw)
		err = canonicaljson.WithSortedJSONBlob(blob, func(write func(io.Writer, bool) error) error {
			for _, check := range []struct {
				quoted bool
				want   []byte
			}{{false, want}, {true, wantQuoted}} {
				var out bytes.Buffer
				if err := write(&out, check.quoted); err != nil {
					return err
				}
				if !bytes.Equal(out.Bytes(), check.want) {
					return fmt.Errorf("len=%d quoted=%v: got %q, want %q", len(raw), check.quoted, truncate(out.Bytes()), truncate(check.want))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("len=%d: %v", len(raw), err)
		}
	}
}

// TestSortedJSONBlobRejectsLikeLegacy keeps the v1 error contract: a document the
// legacy decoder rejects is rejected with the same error, never a partial digest.
func TestSortedJSONBlobRejectsLikeLegacy(t *testing.T) {
	for _, raw := range []string{
		"", " ", `{"a":}`, `[1,]`, `{"a"`, `[1 2]`, "\"unterminated", "\xef\xbb\xbf{}",
		strings.Repeat("[", 10_001) + strings.Repeat("]", 10_001),
		`{"a":` + strings.Repeat("[", 10_001) + strings.Repeat("]", 10_001) + `}`,
	} {
		_, want := canonicaljson.SortedJSON([]byte(raw))
		blob := readAtBlob(t, raw)
		if blob.Len() == 0 {
			continue
		}
		err := canonicaljson.WithSortedJSONBlob(blob, func(write func(io.Writer, bool) error) error {
			return write(io.Discard, false)
		})
		if want == nil {
			t.Fatalf("fixture %d bytes unexpectedly invalid: %v", len(raw), err)
		}
		if err == nil || err.Error() != want.Error() {
			t.Fatalf("error for %d-byte fixture = %v, want %v", len(raw), err, want)
		}
	}
}

// measureIdentityAllocation reports total allocation and the peak sampled
// object heap for one streamed canonical write. Total allocation proves the
// transient cost; the sample proves the retained range index stays bounded while
// the document is live.
func measureIdentityAllocation(tb testing.TB, blob *aipapi.ContentBlob) (total, peak uint64) {
	tb.Helper()
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	measure := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-measure:
				return
			default:
			}
			metrics.Read(sample)
			if value := sample[0].Value.Uint64(); value > peak {
				peak = value
			}
		}
	}()
	err := canonicaljson.WithSortedJSONBlob(blob, func(write func(io.Writer, bool) error) error {
		return write(io.Discard, false)
	})
	close(measure)
	<-sampled
	runtime.ReadMemStats(&after)
	if err != nil {
		tb.Fatalf("streamed write: %v", err)
	}
	if peak < before.HeapAlloc {
		peak = before.HeapAlloc
	}
	return after.TotalAlloc - before.TotalAlloc, peak - before.HeapAlloc
}

// TestSortedJSONBlobWideObjectRangeIndex pins the measured wide-object
// regression: an object of 100,000 members in about 1.2 MB must cost a compact
// range index, not per-member strings and payload-proportional materialization.
func TestSortedJSONBlobWideObjectRangeIndex(t *testing.T) {
	const keys = 100_000
	raw := compactWideObject(keys)
	want, err := canonicaljson.SortedJSON([]byte(raw))
	if err != nil {
		t.Fatalf("legacy decode: %v", err)
	}
	source := &countingSource{data: raw}
	blob, err := aipapi.NewContentBlob(source)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	out.Grow(len(want))
	err = canonicaljson.WithSortedJSONBlob(blob, func(write func(io.Writer, bool) error) error {
		return write(&out, false)
	})
	if err != nil {
		t.Fatalf("streamed write: %v", err)
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("canonical bytes differ for %d members", keys)
	}
	if source.Opens != 1 {
		t.Fatalf("valid document opened %d times; want one range-backed pass", source.Opens)
	}
	if source.MaxRead > 8<<10 {
		t.Fatalf("largest single read is %d bytes; want chunked range reads", source.MaxRead)
	}
	total, peak := measureIdentityAllocation(t, blob)
	t.Logf("document %d bytes, %d members: total allocation %d bytes, peak object heap +%d bytes", len(raw), keys, total, peak)
	if total > 6<<20 {
		t.Fatalf("total allocation %d bytes for %d-byte document; want <= %d", total, len(raw), 6<<20)
	}
	if peak > 8<<20 {
		t.Fatalf("peak object heap growth %d bytes for %d-byte document; want <= %d", peak, len(raw), 8<<20)
	}
}

type liveHeapWriter struct {
	baseline, peak uint64
	next, sent     int
}

func (w *liveHeapWriter) Write(p []byte) (int, error) {
	w.sent += len(p)
	if w.sent >= w.next {
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		if stats.HeapAlloc > w.baseline {
			w.peak = max(w.peak, stats.HeapAlloc-w.baseline)
		}
		w.next = w.sent + (256 << 10)
	}
	return len(p), nil
}

func TestSortedJSONBlobWideObjectFixedWorkingSet(t *testing.T) {
	for _, count := range []int{100_000, 300_000} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			blob := readAtBlob(t, compactWideObject(count))
			runtime.GC()
			var stats runtime.MemStats
			runtime.ReadMemStats(&stats)
			w := &liveHeapWriter{baseline: stats.HeapAlloc}
			err := canonicaljson.WithSortedJSONBlob(blob, func(write func(io.Writer, bool) error) error {
				return write(w, false)
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("members=%d sampled reachable heap growth=%d", count, w.peak)
			if w.peak > 3<<20 {
				t.Fatalf("wide object retained %d bytes; want <= %d", w.peak, 3<<20)
			}
		})
	}
}

func TestSortedJSONBlobWidePagesPreserveOrderingAndDuplicates(t *testing.T) {
	for _, shape := range []struct {
		name           string
		count, padding int
	}{
		{name: "reverse member order", count: 20_000},
		{name: "decoded key budget", count: 2_200, padding: 768},
	} {
		t.Run(shape.name, func(t *testing.T) {
			var b strings.Builder
			b.WriteByte('{')
			pad := func(i int) string { return strings.Repeat("x", shape.padding*(1+i%3)/2) }
			for i := shape.count - 1; i >= 0; i-- {
				if i != shape.count-1 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `"k%06d%s":%d`, i, pad(i), i)
			}
			fmt.Fprintf(&b, `,"\u006b000000%s":{"b":2,"a":1},"k%06d%s":[3,{"z":1,"a":0}]`, pad(0), shape.count/2, pad(shape.count/2))
			b.WriteByte('}')
			raw := b.String()
			want, err := canonicaljson.SortedJSON([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			source := &countingSource{data: raw}
			blob, err := aipapi.NewContentBlob(source)
			if err != nil {
				t.Fatal(err)
			}
			quoted, err := json.Marshal(string(want))
			if err != nil {
				t.Fatal(err)
			}
			err = canonicaljson.WithSortedJSONBlob(blob, func(write func(io.Writer, bool) error) error {
				for i, expected := range [][]byte{want, quoted} {
					var got bytes.Buffer
					if err := write(&got, i == 1); err != nil {
						return err
					}
					if !bytes.Equal(got.Bytes(), expected) {
						return errors.New("paged canonical bytes differ")
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if source.Opens != 1 || source.Bytes > 12*int64(len(raw)) {
				t.Fatalf("paged source opened %d times, read %d bytes for %d-byte document", source.Opens, source.Bytes, len(raw))
			}
		})
	}
}

func TestSortedJSONBlobWidePageDefersKeysThatCannotFitWithoutLosingEarlierNames(t *testing.T) {
	for _, raw := range []string{
		`{"a":1,"z":2,"c` + strings.Repeat("x", 1<<20) + `":3}`,
		`{"a` + strings.Repeat("x", 400<<10) + `":1,"z":2,"c` + strings.Repeat("x", 800<<10) + `":3}`,
	} {
		want, err := canonicaljson.SortedJSON([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		blob := readAtBlob(t, raw)
		var got bytes.Buffer
		err = canonicaljson.WithSortedJSONBlob(blob, func(write func(io.Writer, bool) error) error { return write(&got, false) })
		if err != nil || !bytes.Equal(got.Bytes(), want) {
			t.Fatalf("oversized name lost another member: got %d bytes, want %d: %v", got.Len(), len(want), err)
		}
	}
}

func TestSortedJSONBlobDeferredKeyBudgetRescansExactValues(t *testing.T) {
	var b strings.Builder
	b.WriteByte('{')
	for i, name := range []string{"z", "a", "dup", "dup", "b"} {
		if i != 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"%s":{`, name)
		for k := range 600 {
			if k != 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `"k%06d%s":{"x":%d,"a":[1,2]}`, k, strings.Repeat("q", 512), i)
		}
		b.WriteByte('}')
	}
	b.WriteByte('}')
	raw := b.String()
	want, err := canonicaljson.SortedJSON([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	source := &countingSource{data: raw}
	blob, err := aipapi.NewContentBlob(source)
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	err = canonicaljson.WithSortedJSONBlob(blob, func(write func(io.Writer, bool) error) error { return write(&got, false) })
	if err != nil || !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("deferred budget canonical output changed: %v", err)
	}
	if source.Opens != 1 || source.Bytes > 8*int64(len(raw)) {
		t.Fatalf("deferred budget read %d bytes and opened %d times for %d-byte document", source.Bytes, source.Opens, len(raw))
	}
}

// TestSortedJSONBlobLargeNestingStreamsWithoutRescan holds legal chains beyond
// the former 128-object envelope to one validated pass, no document-sized
// materialization, and no per-level payload rescans.
func TestSortedJSONBlobLargeNestingStreamsWithoutRescan(t *testing.T) {
	largeLeaf := `"` + strings.Repeat("x", 64<<10) + `"`
	cases := []struct {
		name string
		raw  string
		// readFactor bounds source bytes read relative to document size. A chain
		// used to rescan its payload once per nesting level.
		readFactor int64
	}{
		{name: "object chain 120 large leaf", raw: objectChain(120, `"`+strings.Repeat("x", 256<<10)+`"`), readFactor: 4},
		{name: "object chain 300 large leaf", raw: objectChain(300, largeLeaf), readFactor: 4},
		{name: "alternating chain 300 large leaf", raw: alternatingChain(300, largeLeaf), readFactor: 4},
		{name: "nested objects 160", raw: nestedObjects(160), readFactor: 4},
		{name: "deep arrays 2000", raw: deepArrays(2000), readFactor: 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, err := canonicaljson.SortedJSON([]byte(tc.raw))
			if err != nil {
				t.Fatalf("legacy decode: %v", err)
			}
			source := &countingSource{data: tc.raw}
			blob, err := aipapi.NewContentBlob(source)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err = canonicaljson.WithSortedJSONBlob(blob, func(write func(io.Writer, bool) error) error {
				return write(&out, false)
			})
			if err != nil {
				t.Fatalf("streamed write: %v", err)
			}
			if !bytes.Equal(out.Bytes(), want) {
				t.Fatalf("canonical bytes differ: got %q", truncate(out.Bytes()))
			}
			if source.Opens != 1 {
				t.Fatalf("valid document opened %d times; want one range-backed pass", source.Opens)
			}
			if limit := tc.readFactor*int64(len(tc.raw)) + 8<<10; source.Bytes > limit {
				t.Fatalf("read %d source bytes for a %d-byte document; want <= %d (per-level rescan)", source.Bytes, len(tc.raw), limit)
			}
		})
	}
}

// TestSortedJSONBlobPropagatesMidstreamRangeFailure keeps read failures visible
// when they occur during emission, after validation has already read the source.
func TestSortedJSONBlobPropagatesMidstreamRangeFailure(t *testing.T) {
	raw := objectChain(40, `"`+strings.Repeat("y", 4096)+`"`)
	for _, budget := range []int64{int64(len(raw)), int64(len(raw)) + 2048} {
		source := &quotaSource{data: raw, budget: budget}
		blob, err := aipapi.NewContentBlob(source)
		if err != nil {
			t.Fatal(err)
		}
		err = canonicaljson.WithSortedJSONBlob(blob, func(write func(io.Writer, bool) error) error {
			return write(io.Discard, false)
		})
		if !errors.Is(err, aipapi.ErrContentBlobRead) {
			t.Fatalf("budget %d: expected content read error, got %v", budget, err)
		}
	}
}

func truncate(b []byte) []byte {
	if len(b) <= 160 {
		return b
	}
	return append(append([]byte{}, b[:80]...), append([]byte("..."), b[len(b)-80:]...)...)
}
