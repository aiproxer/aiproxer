package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/secretguard"
)

func digestItems(items []aipapi.Item) (string, error) {
	h := sha256.New()
	if err := appendItemsDigest(h, items); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

const itemJSONBufferLimit = 32 << 10

type itemJSONBuffer struct {
	data   []byte
	header []byte
}

const hexDigits = "0123456789abcdef"

// appendItemSizeHeader appends the frame header fmt's "%08x:" produced for
// size: lowercase hex zero-padded to eight digits (wider when size needs
// more digits), then a colon. The digest bytes are unchanged.
func appendItemSizeHeader(dst []byte, size int64) []byte {
	var tmp [17]byte
	tmp[16] = ':'
	pos := 16
	v := uint64(size)
	for digits := 0; digits < 8 || v > 0; digits++ {
		pos--
		tmp[pos] = hexDigits[v&0xf]
		v >>= 4
	}
	return append(dst, tmp[pos:]...)
}

func (b *itemJSONBuffer) Write(p []byte) (int, error) {
	// Retain a bounded prefix while counting the full stream. Large items
	// still use the existing two-pass encoding rather than materializing JSON.
	b.data = append(b.data, p[:min(len(p), itemJSONBufferLimit-len(b.data))]...)
	return len(p), nil
}

func appendItemsDigest(h hash.Hash, items []aipapi.Item) error {
	var buf itemJSONBuffer
	for _, item := range items {
		if err := appendItemDigest(h, item, &buf); err != nil {
			return err
		}
	}
	return nil
}

// appendItemDigest writes exactly the bytes itemDigestFrame materializes:
// an eight-digit lowercase hex size, a colon, then the item's canonical
// JSON (or the zero frame for items that cannot marshal as JSON).
func appendItemDigest(h hash.Hash, item aipapi.Item, buf *itemJSONBuffer) error {
	if err := checkItemSpillLimits(item); err != nil {
		return err
	}
	buf.data = buf.data[:0]
	if cap(buf.data) == 0 {
		buf.data = slices.Grow(buf.data, min(item.PayloadBytes(), itemJSONBufferLimit))
	}
	size, err := canonicaljson.WriteItemJSON(buf, item)
	if errors.Is(err, canonicaljson.ErrItemJSON) {
		// Older watermarks framed items that could not marshal as empty JSON.
		buf.header = appendItemSizeHeader(buf.header[:0], 0)
		_, _ = h.Write(buf.header)
		return nil
	}
	if err != nil {
		return err
	}
	buf.header = appendItemSizeHeader(buf.header[:0], size)
	_, _ = h.Write(buf.header)
	if size <= itemJSONBufferLimit {
		_, _ = h.Write(buf.data)
	} else if _, err := canonicaljson.WriteItemJSON(h, item); err != nil {
		return err
	}
	return nil
}

// itemDigestFrame materializes the exact bytes appendItemDigest writes for
// one item. It is the whole consumed preimage for that item: header plus
// canonical JSON, with no other stream bytes between item boundaries.
func itemDigestFrame(item aipapi.Item) ([]byte, error) {
	if err := checkItemSpillLimits(item); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	size, err := canonicaljson.WriteItemJSON(&buf, item)
	if errors.Is(err, canonicaljson.ErrItemJSON) {
		return []byte("00000000:"), nil
	}
	if err != nil {
		return nil, err
	}
	frame := appendItemSizeHeader(nil, size)
	return append(frame, buf.Bytes()...), nil
}

// appendItemsDigestCollect is appendItemsDigest plus per-item midstate
// recording when memo collection is active. Recording re-encodes each item
// into its exact frame; a frame or marshal failure records an empty slot so
// later items stay aligned.
func appendItemsDigestCollect(h hash.Hash, items []aipapi.Item, base int, memo *WatermarkMemo) error {
	var buf itemJSONBuffer
	for i, item := range items {
		if err := appendItemDigest(h, item, &buf); err != nil {
			return err
		}
		if memo == nil || !memo.collect || memo.closed {
			continue
		}
		recorded := DerivedWatermarkItem{}
		if frame, err := itemDigestFrame(item); err == nil {
			recorded.Frame = frame
			if state, ok := marshalHashState(h); ok {
				recorded.State = state
				copy(recorded.Sum[:], h.Sum(nil))
				recorded.HasWatermark = true
			}
		}
		memo.recordItem(base+i, recorded)
	}
	return nil
}

func isZeroWatermark(w HighWatermark) bool { return w.ItemCount == 0 && w.Digest == "" }

func normalizeText(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	for strings.Contains(s, "\n\n\n") {
		s = strings.ReplaceAll(s, "\n\n\n", "\n\n")
	}
	return s
}

func truncateUTF8(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	b := []byte(s)
	if max <= 3 {
		cut := max
		for cut > 0 && !utf8.Valid(b[:cut]) {
			cut--
		}
		return string(b[:cut])
	}
	cut := max - 3
	for cut > 0 && !utf8.Valid(b[:cut]) {
		cut--
	}
	return string(b[:cut]) + "..."
}

func truncateEntryText(text string, untrusted bool, max int) string {
	if !untrusted {
		return truncateUTF8(text, max)
	}
	if !strings.HasPrefix(text, UntrustedOpen) || !strings.HasSuffix(text, UntrustedClose) {
		return truncateUTF8(text, max)
	}
	innerMax := max - len(UntrustedOpen) - len(UntrustedClose)
	if innerMax <= 0 {
		return ""
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(text, UntrustedOpen), UntrustedClose)
	return UntrustedOpen + truncateUTF8(inner, innerMax) + UntrustedClose
}

func boundUntrusted(text string, max int) string {
	innerMax := max - len(UntrustedOpen) - len(UntrustedClose)
	if innerMax < 1 {
		return ""
	}
	return truncateUTF8(text, innerMax)
}

func likelyDump(text string) bool {
	if strings.Contains(text, "```") || strings.Contains(text, "\x00") {
		return true
	}
	lines := strings.Split(text, "\n")
	if len(lines) >= 4 {
		logLines := 0
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "at ") || strings.HasPrefix(trimmed, "ERROR ") || strings.HasPrefix(trimmed, "INFO ") || strings.HasPrefix(trimmed, "$ ") || strings.HasPrefix(trimmed, "> ") {
				logLines++
			}
		}
		if logLines*2 >= len(lines) {
			return true
		}
	}
	return false
}

func toolOutputRelevant(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "todo") || strings.Contains(lower, "decision") || strings.Contains(lower, "constraint") || strings.Contains(lower, "plan status") || strings.Contains(lower, "task status")
}

// prepareSpilledMessage retains a prefix for the delta and scans the complete
// normalized text for classification and dump detection. A custom redactor
// that needs the complete value uses the ordinary inline callback path.
func prepareSpilledMessage(ctx context.Context, item aipapi.Item, redactor Redactor, limit int) (text string, decision, handled bool, err error) {
	spilled := false
	for _, part := range item.Content {
		_, blob, selected := messageSourcePart(item.Role, part)
		spilled = spilled || (selected && blob != nil)
	}
	if !spilled {
		return "", false, false, nil
	}

	var probe func([]byte) bool
	if redactor == nil {
		if m, ok := secretguard.RequestMatcherFromContext(ctx); ok {
			redactor = MatcherRedactor{Matcher: m}
		}
	}
	if redactor != nil {
		r, ok := redactor.(MatcherRedactor)
		if !ok {
			return "", false, false, nil
		}
		if r.Matcher != nil {
			factory, ok := r.Matcher.(interface{ NewSecretProbe() func([]byte) bool })
			if !ok {
				return "", false, false, nil
			}
			probe = factory.NewSecretProbe()
		}
	}
	summary := messageSummary{role: item.Role, limit: limit, lines: 1, probe: probe}
	joined := false
	for _, part := range item.Content {
		inline, blob, selected := messageSourcePart(item.Role, part)
		if !selected {
			continue
		}
		if joined {
			summary.rune('\n', "\n")
		}
		joined = true
		if blob == nil {
			for len(inline) > 0 {
				r, n := utf8.DecodeRuneInString(inline)
				summary.rune(r, inline[:n])
				inline = inline[n:]
			}
			continue
		}
		if err := blobread.Walk(blob, func(chunk []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			summary.read(chunk)
			return nil
		}); err != nil {
			return "", false, true, err
		}
		summary.finishRunes()
	}
	if summary.cr {
		summary.emit('\r', "\r")
	}
	summary.scanSignal()
	summary.scanProbe()
	if summary.dump || summary.lastLine >= 4 && summary.lastLogs*2 >= summary.lastLine {
		return "", false, true, nil
	}
	if summary.sensitive {
		return "", false, false, nil
	}
	if item.Role == aipapi.RoleAssistant && (!summary.signal || summary.lastText < 12) {
		return "", false, true, nil
	}
	return truncateUTF8(string(summary.prefix[:min(len(summary.prefix), summary.lastText)]), limit),
		item.Role == aipapi.RoleUser && summary.signal, true, nil
}

const (
	sourceSignalOverlap = 64
	sourceScanWindow    = 8 << 10
)

type messageSummary struct {
	role                            aipapi.Role
	limit                           int
	prefix                          []byte
	length, lastText                int
	cr                              bool
	newlines, ticks                 int
	dump                            bool
	linePrefix                      [7]byte
	linePrefixLen                   int
	lineContent, lineLog            bool
	lines, logs, lastLine, lastLogs int
	signal, scanned                 bool
	signalChunk                     []byte
	whitespace                      [2 * sourceSignalOverlap]byte
	whitespaceLen                   int
	partial                         [utf8.UTFMax]byte
	partialLen                      int
	probe                           func([]byte) bool
	probeChunk                      []byte
	sensitive                       bool
}

func (s *messageSummary) read(p []byte) {
	for s.partialLen != 0 && len(p) > 0 {
		s.partial[s.partialLen] = p[0]
		s.partialLen++
		p = p[1:]
		for s.partialLen > 0 && utf8.FullRune(s.partial[:s.partialLen]) {
			r, n := utf8.DecodeRune(s.partial[:s.partialLen])
			s.rune(r, string(s.partial[:n]))
			s.partialLen = copy(s.partial[:], s.partial[n:s.partialLen])
		}
	}
	for len(p) > 0 {
		if !utf8.FullRune(p) {
			s.partialLen = copy(s.partial[:], p)
			break
		}
		r, n := utf8.DecodeRune(p)
		s.rune(r, string(p[:n]))
		p = p[n:]
	}
}

func (s *messageSummary) finishRunes() {
	for i := range s.partialLen {
		s.rune(utf8.RuneError, string(s.partial[i:i+1]))
	}
	s.partialLen = 0
}

func (s *messageSummary) rune(r rune, raw string) {
	if s.cr && r != '\n' {
		s.emit('\r', "\r")
	}
	s.cr = r == '\r'
	if !s.cr {
		s.emit(r, raw)
	}
}

func (s *messageSummary) emit(r rune, raw string) {
	space := unicode.IsSpace(r)
	if s.length == 0 && space {
		return
	}
	if r == '\n' {
		s.newlines++
		if s.newlines > 2 {
			return
		}
	} else {
		s.newlines = 0
	}
	if n := min(len(raw), s.limit-len(s.prefix)+1); n > 0 {
		s.prefix = append(s.prefix, raw[:n]...)
	}
	s.length += len(raw)
	s.recordLine(r, raw, space)
	s.recordSignal(r, raw, space)
	if s.probe != nil && !s.sensitive {
		s.probeChunk = append(s.probeChunk, raw...)
		if len(s.probeChunk) >= sourceScanWindow {
			s.scanProbe()
		}
	}
}

func (s *messageSummary) recordLine(r rune, raw string, space bool) {
	if r == 0 {
		s.dump = true
	}
	if r == '`' {
		s.ticks++
		s.dump = s.dump || s.ticks >= 3
	} else {
		s.ticks = 0
	}
	if r == '\n' {
		s.lines++
		if s.lineLog {
			s.logs++
		}
		s.linePrefixLen, s.lineContent, s.lineLog = 0, false, false
		return
	}
	if !s.lineContent && space {
		return
	}
	s.lineContent = true
	s.linePrefixLen += copy(s.linePrefix[s.linePrefixLen:], raw)
	if space {
		return
	}
	s.lastText, s.lastLine, s.lastLogs = s.length, s.lines, s.logs
	if !s.lineLog {
		text := string(s.linePrefix[:s.linePrefixLen])
		for _, prefix := range []string{"at ", "ERROR ", "INFO ", "$ ", "> "} {
			if strings.HasPrefix(text, prefix) && len(text) > len(prefix) {
				s.lineLog = true
				break
			}
		}
	}
	if s.lineLog {
		s.lastLogs++
	}
}

func (s *messageSummary) recordSignal(r rune, raw string, space bool) {
	if s.signal {
		return
	}
	if space {
		// The longest signal contains fewer than 64 bytes. A longer run of
		// whitespace cannot take part in a signal spanning the run.
		s.whitespaceLen += copy(s.whitespace[s.whitespaceLen:], raw)
		return
	}
	s.signalChunk = append(s.signalChunk, s.whitespace[:s.whitespaceLen]...)
	s.whitespaceLen = 0
	s.signalChunk = utf8.AppendRune(s.signalChunk, unicode.ToLower(r))
	if len(s.signalChunk) >= sourceScanWindow {
		s.scanSignal()
	}
}

func (s *messageSummary) scanSignal() {
	if s.signal || len(s.signalChunk) == 0 {
		return
	}
	if s.role == aipapi.RoleAssistant {
		s.signal = containsSourceSignal(s.signalChunk, planningPatterns)
	} else {
		if !s.scanned {
			for _, prefix := range decisionPrefixes {
				if bytes.HasPrefix(s.signalChunk, []byte(prefix)) {
					s.signal = true
					break
				}
			}
		}
		s.signal = s.signal || containsSourceSignal(s.signalChunk, decisionPatterns)
	}
	s.scanned = true
	// Overlap keeps a signal whose spelling starts just before this cut.
	start := max(0, len(s.signalChunk)-sourceSignalOverlap)
	s.signalChunk = s.signalChunk[:copy(s.signalChunk, s.signalChunk[start:])]
}

func (s *messageSummary) scanProbe() {
	if s.probe != nil && !s.sensitive {
		s.sensitive = s.probe(s.probeChunk)
		s.probeChunk = s.probeChunk[:0]
	}
}
