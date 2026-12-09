package editprecision

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Documented scan defaults.
const (
	DefaultMaxRecentItems        = 8
	DefaultMaxScanBytesPerResult = 8192
	DefaultMaxTotalScanBytes     = 16384
)

// Limits bounds one detector scan.
type Limits struct {
	// MaxRecentItems bounds how many feedback entries a scan reads, counted
	// from the newest entry backwards. One entry is one canonical item under
	// item authority and one message under message authority; the parts of one
	// entry share the per-result and total byte budgets.
	MaxRecentItems int
	// MaxScanBytesPerResult bounds the bytes of one feedback entry that a
	// pattern sees. An oversized entry is inspected from its end only, because
	// a harness usually puts the failure message last; the skipped head is
	// reported through Detection.ScanLimitReached.
	MaxScanBytesPerResult int
	// MaxTotalScanBytes bounds the bytes the patterns see across the whole
	// window. It is spent newest entry first.
	MaxTotalScanBytes int
}

// Fence grammar bounds: a block fence is at least three characters wide and is
// indented by at most three columns.
const (
	minFenceWidth  = 3
	maxFenceIndent = 3
)

// DefaultLimits returns the documented defaults.
func DefaultLimits() Limits {
	return Limits{
		MaxRecentItems:        DefaultMaxRecentItems,
		MaxScanBytesPerResult: DefaultMaxScanBytesPerResult,
		MaxTotalScanBytes:     DefaultMaxTotalScanBytes,
	}
}

func (l Limits) validate() error {
	switch {
	case l.MaxRecentItems < 1:
		return fmt.Errorf("%s: max_recent_items must be at least 1", ID)
	case l.MaxScanBytesPerResult < 1:
		return fmt.Errorf("%s: max_scan_bytes_per_result must be at least 1", ID)
	case l.MaxTotalScanBytes < 1:
		return fmt.Errorf("%s: max_total_scan_bytes must be at least 1", ID)
	}
	return nil
}

// Detection is the result of one scan.
type Detection struct {
	// PatternID is the built-in signature that matched, or "" when nothing
	// matched.
	PatternID string
	// ScanLimitReached reports that a limit stopped the scan before the whole
	// latest-feedback window was inspected. A caller that sees no PatternID and
	// ScanLimitReached true must report a scan-limit skip, not "not triggered".
	ScanLimitReached bool
}

// Triggered reports whether a built-in signature matched.
func (d Detection) Triggered() bool { return d.PatternID != "" }

// Detector scans the latest-feedback window of a canonical call for a built-in
// edit-failure signature. It is immutable after construction and holds no
// per-request, per-session, or process state, so one Detector serves concurrent
// calls.
type Detector struct {
	limits   Limits
	patterns []signature
}

// NewDetector compiles the built-in signature catalog and returns a detector
// bounded by limits. Every pattern is compiled here; the scan path never
// compiles a pattern.
func NewDetector(limits Limits) (*Detector, error) {
	if err := limits.validate(); err != nil {
		return nil, err
	}
	patterns, err := compileSignatures()
	if err != nil {
		return nil, err
	}
	return &Detector{limits: limits, patterns: patterns}, nil
}

// Detect returns the newest built-in signature found in the latest-feedback
// window of call.
//
// The window is the newest contiguous run of tool-result feedback: the walk
// starts at the end of the authoritative trajectory, keeps reading tool-result
// entries, and stops at the first entry that is not one. An assistant turn, an
// assistant tool execution, a reasoning or compaction item, a system or
// developer entry, and any other item kind are all stop boundaries, so a
// failure that a later assistant turn already answered is never read again.
//
// A single terminal user message is read on its own, because some harnesses
// forward tool failures as user text, and it also ends the window: a user turn
// restarts the agent loop, so feedback behind it is stale. That message is
// user-authored text, so fenced code blocks in it are not read: a pasted error
// log is not feedback from a tool run. Fences are not stripped from tool
// results, because tool output is the feedback channel and a harness that
// wrapped its output in a fence would otherwise lose every detection.
//
// Item authority wins whenever call.HasItemAuthority() reports true, including
// for an empty item slice. Messages and Items are never read as two histories.
// Instructions are never read.
func (d *Detector) Detect(call aipapi.Call) Detection {
	detection, _ := d.detect(call)
	return detection
}

func (d *Detector) detect(call aipapi.Call) (Detection, error) {
	b := budget{
		limits: d.limits,
		total:  d.limits.MaxTotalScanBytes,
		entry:  d.limits.MaxScanBytesPerResult,
	}
	var detection Detection
	if call.HasItemAuthority() {
		detection = d.scanItems(&b, call.Items)
	} else {
		detection = d.scanMessages(&b, call.Messages)
	}
	if b.err != nil {
		return Detection{}, b.err
	}
	return detection, nil
}

// scanMessages applies the window to message authority.
func (d *Detector) scanMessages(b *budget, msgs []aipapi.Message) Detection {
	last := len(msgs) - 1
	if last >= 0 && msgs[last].Role == aipapi.RoleUser {
		b.readProse()
		id := d.scanParts(b, msgs[last].Parts)
		return Detection{PatternID: id, ScanLimitReached: b.limitReached}
	}
	entries := 0
	for i := last; i >= 0; i-- {
		if msgs[i].Role != aipapi.RoleTool {
			break
		}
		if entries == d.limits.MaxRecentItems {
			b.limitReached = true
			break
		}
		entries++
		b.startEntry()
		if id := d.scanParts(b, msgs[i].Parts); id != "" {
			return Detection{PatternID: id, ScanLimitReached: b.limitReached}
		}
	}
	return Detection{ScanLimitReached: b.limitReached}
}

// scanParts scans the text-bearing parts of one feedback entry.
func (d *Detector) scanParts(b *budget, parts []aipapi.Part) string {
	for _, p := range parts {
		switch p.Kind {
		case aipapi.PartToolResult, aipapi.PartText:
			if id := d.scanPayload(b, p.Text, p.TextBlob); id != "" {
				return id
			}
			if p.Kind == aipapi.PartToolResult {
				if id := d.scanPayload(b, string(p.Content), p.ContentBlob); id != "" {
					return id
				}
			}
		}
	}
	return ""
}

// scanItems applies the window to item authority.
func (d *Detector) scanItems(b *budget, items []aipapi.Item) Detection {
	last := len(items) - 1
	if last >= 0 && isUserMessageItem(items[last]) {
		b.readProse()
		id := d.scanItem(b, items[last])
		return Detection{PatternID: id, ScanLimitReached: b.limitReached}
	}
	entries := 0
	for i := last; i >= 0; i-- {
		if !isToolResultItem(items[i]) {
			break
		}
		if entries == d.limits.MaxRecentItems {
			b.limitReached = true
			break
		}
		entries++
		b.startEntry()
		if id := d.scanItem(b, items[i]); id != "" {
			return Detection{PatternID: id, ScanLimitReached: b.limitReached}
		}
	}
	return Detection{ScanLimitReached: b.limitReached}
}

// scanItem scans the text-bearing payloads of one item feedback entry. An item
// whose payload is absent or the wrong shape contributes no text; the scan
// continues with the next entry rather than failing the request.
func (d *Detector) scanItem(b *budget, it aipapi.Item) string {
	if tr := it.ToolResult; tr != nil {
		if id := d.scanPayload(b, tr.Output, tr.OutputBlob); id != "" {
			return id
		}
		for _, cp := range tr.Parts {
			if cp.Kind != aipapi.ContentPartText {
				continue
			}
			if id := d.scanPayload(b, cp.Text, cp.TextBlob); id != "" {
				return id
			}
		}
		return ""
	}
	for _, cp := range it.Content {
		switch cp.Kind {
		case aipapi.ContentPartText, aipapi.ContentPartToolResult:
			if id := d.scanPayload(b, cp.Text, cp.TextBlob); id != "" {
				return id
			}
		}
	}
	return ""
}

// isToolResultItem reports whether it carries tool-result feedback. A
// tool-result item keeps its place in the window even when its payload is
// missing.
func isToolResultItem(it aipapi.Item) bool {
	switch it.Kind {
	case aipapi.ItemKindToolResult:
		return true
	case aipapi.ItemKindMessage:
		return it.Role == aipapi.RoleTool
	}
	return false
}

func isUserMessageItem(it aipapi.Item) bool {
	return it.Kind == aipapi.ItemKindMessage && it.Role == aipapi.RoleUser
}

func (d *Detector) scanPayload(b *budget, inline string, blob *aipapi.ContentBlob) string {
	if b.err != nil {
		return ""
	}
	if blob == nil {
		return d.scanText(b, inline)
	}
	allow := min(b.entry, b.total)
	size := blob.Len()
	if size == 0 {
		return ""
	}
	if allow == 0 {
		b.limitReached = true
		return ""
	}
	skip := max(0, size-int64(allow))
	truncated := skip > 0
	var tail strings.Builder
	tail.Grow(int(size - skip))
	b.err = blobread.Walk(blob, func(p []byte) error {
		drop := min(skip, int64(len(p)))
		skip -= drop
		tail.Write(p[drop:])
		return nil
	})
	if b.err != nil {
		return ""
	}
	text := tail.String()
	if truncated {
		b.limitReached = true
		text = trimToRuneStart(text)
	}
	return d.scanText(b, text)
}

// scanText charges text against the scan budget and matches it against the
// signature catalog in catalog order. Under prose reading, fenced code is
// removed from the charged text before any pattern sees it.
func (d *Detector) scanText(b *budget, text string) string {
	bounded := b.take(text)
	if bounded == "" {
		return ""
	}
	if b.fences != nil {
		bounded = b.fences.strip(bounded)
		if bounded == "" {
			return ""
		}
	}
	for _, sig := range d.patterns {
		if sig.pattern.MatchString(bounded) {
			return sig.id
		}
	}
	return ""
}

// budget tracks the byte allowances left in one scan.
type budget struct {
	limits       Limits
	total        int
	entry        int
	limitReached bool
	err          error
	// fences is non-nil only while a run of text is user-authored prose, where
	// fenced code blocks are not read. It carries the open-fence state across
	// the text-bearing payloads of one terminal user message.
	fences *fence
}

// readProse switches the budget to prose reading.
func (b *budget) readProse() { b.fences = &fence{} }

// fence is the fenced-code state of one run of prose: whether a fence is open,
// with which marker character, and at least how wide the closing run must be.
type fence struct {
	open   bool
	marker byte
	width  int
}

// strip returns the lines of text that are outside fenced code, carrying the
// open-fence state to the next payload.
//
// A fence opens on a line whose first non-blank run is three or more backticks
// or tildes, indented by at most three columns. It closes on a later line whose
// first non-blank run is the same character, at least as wide as the opening
// run, with nothing but whitespace after it. The opening line, the closing line,
// and everything between them are dropped. An unterminated fence therefore hides
// every line after its opening line, which is the conservative choice: an
// unparsed code block is treated as code, never as feedback.
func (f *fence) strip(text string) string {
	if !f.open && !strings.ContainsAny(text, "`~") {
		return text
	}
	var out strings.Builder
	out.Grow(len(text))
	for len(text) > 0 {
		line := text
		if idx := strings.IndexByte(text, '\n'); idx >= 0 {
			line, text = text[:idx+1], text[idx+1:]
		} else {
			text = ""
		}
		if f.open {
			if f.closes(line) {
				f.open = false
			}
			continue
		}
		if marker, width, ok := opensFence(line); ok {
			f.open, f.marker, f.width = true, marker, width
			continue
		}
		out.WriteString(line)
	}
	return out.String()
}

// closes reports whether line closes the open fence.
func (f *fence) closes(line string) bool {
	trimmed, indent := fenceLine(line)
	if trimmed == "" || indent > maxFenceIndent {
		return false
	}
	width := 0
	for width < len(trimmed) && trimmed[width] == f.marker {
		width++
	}
	if width < f.width {
		return false
	}
	return strings.TrimSpace(trimmed[width:]) == ""
}

// opensFence reports the marker and width when line opens a fenced code block.
func opensFence(line string) (byte, int, bool) {
	trimmed, indent := fenceLine(line)
	if indent > maxFenceIndent || len(trimmed) < minFenceWidth {
		return 0, 0, false
	}
	marker := trimmed[0]
	if marker != '`' && marker != '~' {
		return 0, 0, false
	}
	width := 0
	for width < len(trimmed) && trimmed[width] == marker {
		width++
	}
	if width < minFenceWidth {
		return 0, 0, false
	}
	return marker, width, true
}

// fenceLine trims the line ending and reports the leading blank width of what
// remains. A fence marker must start a line, so an inline run of backticks never
// opens or closes a fence.
func fenceLine(line string) (string, int) {
	line = strings.TrimSuffix(line, "\n")
	line = strings.TrimSuffix(line, "\r")
	indent := 0
	for indent < len(line) && (line[indent] == ' ' || line[indent] == '\t') {
		indent++
	}
	return line[indent:], indent
}

// startEntry resets the per-entry allowance.
func (b *budget) startEntry() { b.entry = b.limits.MaxScanBytesPerResult }

// take returns the part of text that the patterns may see and charges it. The
// returned slice never exceeds the per-entry or total allowance, so a pattern
// never reads past either budget.
func (b *budget) take(text string) string {
	if text == "" {
		return ""
	}
	allow := min(b.entry, b.total)
	if allow < 1 {
		b.limitReached = true
		return ""
	}
	if len(text) > allow {
		b.limitReached = true
		text = trimToRuneStart(text[len(text)-allow:])
	}
	b.entry -= len(text)
	b.total -= len(text)
	return text
}

// trimToRuneStart drops a leading UTF-8 continuation prefix so a tail slice
// starts on a character boundary.
func trimToRuneStart(s string) string {
	for len(s) > 0 && !utf8.RuneStart(s[0]) {
		s = s[1:]
	}
	return s
}
