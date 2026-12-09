package runtime

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// countingBlobSource records every payload access so a test can prove the
// instruction identity encodes each instruction exactly once.
type countingBlobSource struct {
	data string

	mu     sync.Mutex
	opens  int
	reads  int
	bytes  int64
	closed int
}

func (s *countingBlobSource) Len() int64       { return int64(len(s.data)) }
func (s *countingBlobSource) SHA256() [32]byte { return sha256.Sum256([]byte(s.data)) }

func (s *countingBlobSource) Open() (io.ReadCloser, error) {
	s.mu.Lock()
	s.opens++
	s.mu.Unlock()
	return &countingBlobReader{Reader: strings.NewReader(s.data), source: s}, nil
}

func (s *countingBlobSource) counts() (opens, reads int, bytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opens, s.reads, s.bytes
}

type countingBlobReader struct {
	*strings.Reader
	source *countingBlobSource
}

func (r *countingBlobReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.source.mu.Lock()
	r.source.reads++
	r.source.bytes += int64(n)
	r.source.mu.Unlock()
	return n, err
}

func (r *countingBlobReader) Close() error {
	r.source.mu.Lock()
	r.source.closed++
	r.source.mu.Unlock()
	return nil
}

func countingInstructionCall(t *testing.T, payload string, count int) (aipapi.Call, []*countingBlobSource) {
	t.Helper()
	call := aipapi.Call{}
	sources := make([]*countingBlobSource, 0, count)
	for range count {
		source := &countingBlobSource{data: payload}
		blob, err := aipapi.NewContentBlob(source)
		require.NoError(t, err)
		sources = append(sources, source)
		call.Instructions = append(call.Instructions, aipapi.Message{
			Role:  aipapi.RoleSystem,
			Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: blob}},
		})
	}
	return call, sources
}

// TestSystemPromptDigest_EncodesEachSpillInstructionOnce proves the identity is
// computed in a single streaming pass: each instruction payload is opened and
// read exactly once, never once to measure a length and again to hash.
func TestSystemPromptDigest_EncodesEachSpillInstructionOnce(t *testing.T) {
	t.Parallel()
	const payload = "instruction\r\n<é>"
	call, sources := countingInstructionCall(t, payload, 2)
	if _, ok := systemPromptDigest(call, nil, seamTestKey()); !ok {
		t.Fatal("digest must be computable")
	}
	for i, source := range sources {
		opens, reads, bytes := source.counts()
		t.Logf("instruction %d: opens=%d reads=%d bytes=%d", i, opens, reads, bytes)
		if opens != 1 || bytes != int64(len(payload)) {
			t.Fatalf("instruction %d opened %d times and read %d payload bytes; want exactly 1 open and %d bytes (reads=%d)", i, opens, bytes, len(payload), reads)
		}
		if reads == 0 {
			t.Fatalf("instruction %d was never read", i)
		}
	}
}

// digestRecord is one decoded instruction record: a region, the effective
// position that placed it, and the canonical JSON payload between the header and
// the terminator.
type digestRecord struct {
	region   byte
	position uint64
	payload  []byte
}

// decodeSystemPromptDigestPreimage decodes records only through the documented
// framing: a nine-byte header, a JSON payload, and a NUL terminator. A payload
// that contained a raw NUL byte would end the record early and fail JSON
// validation, so a successful decode proves the terminator is unambiguous.
func decodeSystemPromptDigestPreimage(t *testing.T, preimage []byte) []digestRecord {
	t.Helper()
	var records []digestRecord
	for len(preimage) > 0 {
		require.GreaterOrEqual(t, len(preimage), 9, "a record header is nine bytes")
		region := preimage[0]
		position := binary.BigEndian.Uint64(preimage[1:9])
		rest := preimage[9:]
		end := bytes.IndexByte(rest, systemPromptDigestRecordTerminator)
		require.NotEqual(t, -1, end, "every record ends in a NUL terminator")
		payload := rest[:end]
		require.NotContains(t, payload, byte(0), "a payload never contains the terminator")
		require.True(t, json.Valid(payload), "a payload is one complete JSON value: %q", payload)
		records = append(records, digestRecord{region: region, position: position, payload: payload})
		preimage = rest[end+1:]
	}
	return records
}

// orderedDigestRecord is one decoded ordered instruction record: the
// effective placement and the keyed semantic leaf of the instruction.
type orderedDigestRecord struct {
	position uint64
	leaf     [32]byte
}

// decodeOrderedSystemPromptDigestPreimage decodes records only through the
// documented ordered framing: a fixed-width eight-byte position followed by a
// 32-byte leaf. A length that is not a whole number of records is rejected, so
// no partial or merged record can be read as a valid preimage.
func decodeOrderedSystemPromptDigestPreimage(t *testing.T, preimage []byte) []orderedDigestRecord {
	t.Helper()
	require.Zero(t, len(preimage)%systemPromptOrderedDigestRecordWidth, "an ordered preimage is a whole number of fixed-width records")
	records := make([]orderedDigestRecord, 0, len(preimage)/systemPromptOrderedDigestRecordWidth)
	for len(preimage) > 0 {
		records = append(records, orderedDigestRecord{
			position: binary.BigEndian.Uint64(preimage[:8]),
			leaf:     [32]byte(preimage[8:systemPromptOrderedDigestRecordWidth]),
		})
		preimage = preimage[systemPromptOrderedDigestRecordWidth:]
	}
	return records
}

// TestSystemPromptDigestPreimage_LegacyRoundTripsAdversarialContent proves the
// legacy frame is self-delimiting for content chosen to look like framing
// bytes: raw NUL and C0 controls, invalid UTF-8, quotes/braces, escaped
// controls in a raw JSON field, and a spill-backed payload. Each instruction
// must decode as exactly one complete JSON record, so the one-pass framing
// cannot merge or split records.
func TestSystemPromptDigestPreimage_LegacyRoundTripsAdversarialContent(t *testing.T) {
	t.Parallel()
	headerBytes := string([]byte{0, 0, 0, 0, 0, 0, 0, 0, 1, 0})
	nasty := "\x00\x01\ttabbed\nline\"" + headerBytes + `\{"role":"system"}<é>`
	invalidUTF8 := "prefix\xff\xfesuffix"
	escapedControls := `{"k":"\u0000\u0001\\\"<é>","n":[1,2,{"b":null}]}`

	spillSource := &countingBlobSource{data: "spill\x00payload\x01"}
	spillBlob, err := aipapi.NewContentBlob(spillSource)
	require.NoError(t, err)

	call := aipapi.Call{
		Instructions: []aipapi.Message{
			{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart(nasty)}},
			{Role: aipapi.RoleDeveloper, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, Content: json.RawMessage(escapedControls)}}},
			{Role: aipapi.RoleDeveloper, Parts: []aipapi.Part{aipapi.TextPart(invalidUTF8)}},
		},
		Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("ordinary")}},
			{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: spillBlob}}},
		},
	}

	var preimage bytes.Buffer
	if !writeSystemPromptDigestPreimage(&preimage, call, nil) {
		t.Fatal("preimage must encode")
	}
	records := decodeSystemPromptDigestPreimage(t, preimage.Bytes())
	var regions []byte
	var positions []uint64
	for _, record := range records {
		regions = append(regions, record.region)
		positions = append(positions, record.position)
	}
	require.Equal(t, []byte{
		systemPromptDigestRegionInstructions,
		systemPromptDigestRegionInstructions,
		systemPromptDigestRegionInstructions,
		systemPromptDigestRegionMessages,
	}, regions)
	require.Equal(t, []uint64{0, 1, 2, 4}, positions)
}

// TestOrderedSystemPromptDigestPreimage_AttestsEveryInstruction proves the
// ordered frame is a sequence of fixed-width (position, keyed leaf) records and
// that each leaf is the exact semantic leaf of the instruction it names. The
// adversarial content includes raw NUL, invalid UTF-8 and framing-looking
// bytes, so a leaf that still matches the encoder is evidence that the leaf
// attests the content rather than a plausible-looking prefix.
func TestOrderedSystemPromptDigestPreimage_AttestsEveryInstruction(t *testing.T) {
	t.Parallel()
	key := seamTestKey()
	headerBytes := string([]byte{0, 0, 0, 0, 0, 0, 0, 1, 2, 3})
	nasty := "\x00\x01\ttabbed\nline\"" + headerBytes + `\{"role":"system"}<é>`
	invalidUTF8 := "prefix\xff\xfesuffix"
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ordinary"}}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: nasty}}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleDeveloper, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: invalidUTF8}}},
	}}

	var preimage bytes.Buffer
	require.True(t, writeOrderedSystemPromptDigestPreimage(&preimage, call, nil, key, orderedInstructionLeaves{}))
	records := decodeOrderedSystemPromptDigestPreimage(t, preimage.Bytes())

	var want []orderedDigestRecord
	var effective uint64
	for _, item := range call.Items {
		if item.Kind == aipapi.ItemKindMessage && isProviderInstructionRole(item.Role) {
			leaf, ok := itemSemanticLeaf(item, key)
			require.True(t, ok)
			want = append(want, orderedDigestRecord{position: effective, leaf: leaf})
			effective++
			continue
		}
		effective++
	}
	require.Len(t, want, 2)
	require.Equal(t, want, records)
	require.Equal(t, uint64(1), records[0].position)
	require.Equal(t, uint64(2), records[1].position)
}

// TestSystemPromptDigestPreimage_EmptyWritesNothing pins the empty identity:
// with no instructions the preimage is only the caller's domain frame, never a
// phantom record.
func TestSystemPromptDigestPreimage_EmptyWritesNothing(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}}}}
	var legacy bytes.Buffer
	if !writeSystemPromptDigestPreimage(&legacy, call, nil) {
		t.Fatal("preimage must encode")
	}
	require.Empty(t, legacy.Bytes())

	ordered := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}},
	}}
	var orderedPreimage bytes.Buffer
	require.True(t, writeOrderedSystemPromptDigestPreimage(&orderedPreimage, ordered, nil, seamTestKey(), orderedInstructionLeaves{}))
	require.Empty(t, orderedPreimage.Bytes())
}

// TestSystemPromptDigest_ItemAuthorityReadsEachSpillInstructionOnce proves the
// single-pass property for item-authority trajectories too.
func TestSystemPromptDigest_ItemAuthorityReadsEachSpillInstructionOnce(t *testing.T) {
	t.Parallel()
	source := &countingBlobSource{data: "item-instruction\x00payload"}
	blob, err := aipapi.NewContentBlob(source)
	require.NoError(t, err)
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}},
	}}
	if _, ok := systemPromptDigest(call, nil, seamTestKey()); !ok {
		t.Fatal("digest must be computable")
	}
	opens, _, bytesRead := source.counts()
	require.Equal(t, 1, opens)
	require.Equal(t, int64(len(source.data)), bytesRead)
}

// TestSystemPromptDigest_RejectsRawNULInRawJSON proves the legacy framing
// invariant is enforced, not assumed: a raw JSON instruction carrying a literal
// NUL byte is not valid JSON, so the encoder rejects it and no identity is
// published. The terminator therefore never competes with payload bytes that
// reached the MAC.
func TestSystemPromptDigest_RejectsRawNULInRawJSON(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Instructions: []aipapi.Message{{
		Role:  aipapi.RoleSystem,
		Parts: []aipapi.Part{{Kind: aipapi.PartJSON, Content: json.RawMessage("{\"k\":\"a\x00b\"}")}},
	}}}
	var preimage bytes.Buffer
	require.False(t, writeSystemPromptDigestPreimage(&preimage, call, nil))
	_, ok := systemPromptDigest(call, nil, seamTestKey())
	require.False(t, ok)
}

// TestOrderedSystemPromptDigest_RejectsUnencodableInstruction proves the ordered
// frame fails closed for the same hostile raw JSON: the leaf is the canonical
// semantic encoding, so an invalid instruction yields no identity rather than a
// record whose leaf would describe different bytes.
func TestOrderedSystemPromptDigest_RejectsUnencodableInstruction(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage,
		Role: aipapi.RoleSystem,
		Content: []aipapi.ContentPart{{
			Kind:       aipapi.ContentPartText,
			Text:       "policy",
			Annotation: &aipapi.AnnotationPart{Type: "x", Data: json.RawMessage("{")},
		}},
	}}}
	var preimage bytes.Buffer
	require.False(t, writeOrderedSystemPromptDigestPreimage(&preimage, call, nil, seamTestKey(), orderedInstructionLeaves{}))
	_, ok := systemPromptDigest(call, nil, seamTestKey())
	require.False(t, ok)
}
