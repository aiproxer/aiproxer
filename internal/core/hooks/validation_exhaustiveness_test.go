package hooks_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	corehooks "github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestEventKindSamples_EveryDeclaredKindValidatedAndHookAccepted is the
// mechanical EventKind exhaustiveness guard: every EventKind constant declared
// in pkg/aipapi/events.go must register a minimal sample that both
// ValidateEventEnvelope and ValidateEventAfterResponseHook accept. Adding a
// new EventKind without a sample fails here instead of shipping a kind that a
// later switch forgets.
func TestEventKindSamples_EveryDeclaredKindValidatedAndHookAccepted(t *testing.T) {
	t.Parallel()
	root := eventKindGuardRepoRoot(t)
	declared := declaredEventKinds(t, filepath.Join(root, "pkg", "aipapi"))
	if len(declared) == 0 {
		t.Fatal("no EventKind constants found in pkg/aipapi; parser or path is wrong")
	}
	samples := eventKindSamples()
	for name, kindValue := range declared {
		sample, ok := samples[name]
		if !ok {
			t.Errorf("EventKind %s (%q) has no registered sample in eventKindSamples; add a minimal valid event for it", name, kindValue)
			continue
		}
		if string(sample.Kind) != kindValue {
			t.Errorf("sample for %s carries Kind %q, want declared value %q", name, sample.Kind, kindValue)
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ev := sample
			if err := aipapi.ValidateEventEnvelope(&ev); err != nil {
				t.Fatalf("sample for %s rejected by ValidateEventEnvelope: %v", name, err)
			}
			if err := corehooks.ValidateEventAfterResponseHook("event-kind-guard", &ev); err != nil {
				t.Fatalf("sample for %s rejected by ValidateEventAfterResponseHook: %v", name, err)
			}
		})
	}
	for name := range samples {
		if _, ok := declared[name]; !ok {
			t.Errorf("sample registered for %s, but no such EventKind constant is declared", name)
		}
	}
}

// TestDeclaredEventKinds_UntypedConstsOutsideBlockIgnored pins the const
// scoping rule of the guard parser: type/value inheritance applies only
// within one const declaration, so untyped constants declared after an
// EventKind block are not misclassified as EventKinds, while an omitted
// value inside the block inherits the previous line.
func TestDeclaredEventKinds_UntypedConstsOutsideBlockIgnored(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "events.go")
	src := "package aipapi\n\n" +
		"const (\n" +
		"\tEventFoo EventKind = \"foo\"\n" +
		"\tEventBar EventKind = \"bar\"\n" +
		"\tEventBarOmitted\n" +
		")\n\n" +
		"const MaxFoo = 64\n\n" +
		"const tag = \"x\"\n\n" +
		"const (\n" +
		"\tEventQux EventKind = \"qux\"\n" +
		")\n\n" +
		"const (\n" +
		"\tEventTyped EventKind = \"typed\"\n" +
		"\tunrelatedMixed = 1\n" +
		"\tanotherMixed\n" +
		")\n"
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	declared := declaredEventKinds(t, dir)
	want := map[string]string{"EventFoo": "foo", "EventBar": "bar", "EventBarOmitted": "bar", "EventQux": "qux", "EventTyped": "typed"}
	if len(declared) != len(want) {
		t.Fatalf("declared = %v, want %v", declared, want)
	}
	for name, value := range want {
		if declared[name] != value {
			t.Errorf("declared[%s] = %q, want %q (all: %v)", name, declared[name], value, declared)
		}
	}
}

// TestDeclaredEventKinds_ConversionOtherFileAndUntypedEventConsts pins the
// remaining declaration shapes the guard must not miss: EventKind conversion
// literals, untyped Event-prefixed string constants, kinds declared in other
// files of the package directory, and value inheritance inside those files.
func TestDeclaredEventKinds_ConversionOtherFileAndUntypedEventConsts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	eventsSrc := "package aipapi\n\n" +
		"const (\n" +
		"\tEventFoo EventKind = \"foo\"\n" +
		")\n\n" +
		"const EventConverted = EventKind(\"converted\")\n\n" +
		"const (\n" +
		"\tEventPlain = \"plain\"\n" +
		"\tEventPlainOmitted\n" +
		")\n\n" +
		"const MaxFoo = 64\n"
	otherSrc := "package aipapi\n\n" +
		"const (\n" +
		"\tEventOther EventKind = \"other\"\n" +
		"\tEventOtherOmitted\n" +
		")\n"
	if err := os.WriteFile(filepath.Join(dir, "events.go"), []byte(eventsSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "kinds.go"), []byte(otherSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	declared := declaredEventKinds(t, dir)
	want := map[string]string{
		"EventFoo": "foo", "EventConverted": "converted",
		"EventPlain": "plain", "EventPlainOmitted": "plain",
		"EventOther": "other", "EventOtherOmitted": "other",
	}
	if len(declared) != len(want) {
		t.Fatalf("declared = %v, want %v", declared, want)
	}
	for name, value := range want {
		if declared[name] != value {
			t.Errorf("declared[%s] = %q, want %q (all: %v)", name, declared[name], value, declared)
		}
	}
}

// eventKindGuardRepoRoot walks upward from the test working directory to the
// module root, the same resolution pattern internal/archtest uses.
func eventKindGuardRepoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for range 16 {
		if _, err := os.Stat(filepath.Join(wd, "go.mod")); err == nil {
			return wd
		}
		parent := filepath.Dir(wd)
		if parent == wd {
			break
		}
		wd = parent
	}
	t.Fatal("could not find go.mod above test working directory")
	return ""
}

// declaredEventKinds scrapes EventKind const declarations from every
// non-test Go file in dir, mapping each constant name to its declared string
// value. A constant counts as an EventKind when it is typed EventKind, is an
// EventKind conversion literal, or is an untyped Event-prefixed string
// constant (fail-loud: a future kind must not escape the guard by changing
// its declaration shape).
func declaredEventKinds(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	declared := make(map[string]string)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		collectDeclaredEventKinds(t, filepath.Join(dir, name), declared)
	}
	return declared
}

func collectDeclaredEventKinds(t *testing.T, path string, declared map[string]string) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		// Type/value inheritance applies only within one const declaration
		// and only to a spec that omits its expression list.
		var prevType ast.Expr
		var prevValues []ast.Expr
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			typ, values := vs.Type, vs.Values
			if len(values) == 0 {
				values = prevValues
				if typ == nil {
					typ = prevType
				}
			}
			// The effective type is this spec's explicit type, or the inherited
			// one only when the expression list is omitted. A spec carrying
			// its own values therefore resets inheritance even when it omits
			// the type (untyped), so a later omitted spec cannot resurrect a
			// stale typed block.
			prevType = typ
			if len(vs.Values) > 0 {
				prevValues = vs.Values
			}
			typedKind := false
			if ident, ok := typ.(*ast.Ident); ok && ident.Name == "EventKind" {
				typedKind = true
			}
			for i, name := range vs.Names {
				if i >= len(values) {
					if typedKind {
						t.Fatalf("%s: const %s has no value expression", path, name.Name)
					}
					continue
				}
				value, isString := constStringValue(values[i])
				included := typedKind || isEventKindConversion(values[i]) ||
					(typ == nil && strings.HasPrefix(name.Name, "Event") && isString)
				if !included {
					continue
				}
				if !isString {
					t.Fatalf("%s: const %s value is not a string literal", path, name.Name)
				}
				if _, dup := declared[name.Name]; dup {
					t.Fatalf("%s: duplicate EventKind const %s", path, name.Name)
				}
				declared[name.Name] = value
			}
		}
	}
}

// constStringValue extracts the string literal value of a const expression,
// accepting a plain string literal or an EventKind("...") conversion.
func constStringValue(expr ast.Expr) (string, bool) {
	switch v := expr.(type) {
	case *ast.BasicLit:
		if v.Kind != token.STRING {
			return "", false
		}
		unquoted, err := strconv.Unquote(v.Value)
		return unquoted, err == nil
	case *ast.CallExpr:
		if isEventKindConversion(expr) && len(v.Args) == 1 {
			return constStringValue(v.Args[0])
		}
	}
	return "", false
}

func isEventKindConversion(expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	ident, ok := call.Fun.(*ast.Ident)
	return ok && ident.Name == "EventKind"
}

// eventKindSamples returns one minimal valid event per EventKind constant,
// keyed by constant name. Fields each kind requires (tool call id, decision,
// reasoning payload, carried item, assistant ref) are set so the sample is
// envelope-valid as-is.
func eventKindSamples() map[string]aipapi.Event {
	return map[string]aipapi.Event{
		"EventDecisionResult": {
			Kind: aipapi.EventDecisionResult,
			Decision: &aipapi.DecisionResult{
				Model:   "guard-model",
				Answers: []aipapi.DecisionAnswer{{QuestionID: "q1", Kind: aipapi.DecisionKindNoul, PTrue: 0.8}},
			},
		},
		"EventResponseStarted":         {Kind: aipapi.EventResponseStarted},
		"EventMessageStarted":          {Kind: aipapi.EventMessageStarted},
		"EventTextDelta":               {Kind: aipapi.EventTextDelta, Delta: "hello"},
		"EventReasoningDelta":          {Kind: aipapi.EventReasoningDelta, Delta: "thinking"},
		"EventReasoningSignatureDelta": {Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-guard"},
		"EventReasoningOpaqueDelta":    {Kind: aipapi.EventReasoningOpaqueDelta, Opaque: []byte(`{"type":"redacted_thinking","data":"guard"}`)},
		"EventReasoningPart": {
			Kind: aipapi.EventReasoningPart,
			Reasoning: &aipapi.ReasoningPart{
				Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
				Opaque:  []byte(`{"id":"rs_guard","type":"reasoning","summary":[]}`),
			},
		},
		"EventToolCallStarted":   {Kind: aipapi.EventToolCallStarted, ToolCallID: "call_guard", ToolName: "guard_tool"},
		"EventToolCallArgsDelta": {Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call_guard", Delta: `{}`},
		"EventToolCallFinished":  {Kind: aipapi.EventToolCallFinished, ToolCallID: "call_guard"},
		"EventUsageDelta": {
			Kind:          aipapi.EventUsageDelta,
			InputTokens:   11,
			OutputTokens:  7,
			UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true},
		},
		"EventWarning":          {Kind: aipapi.EventWarning, WarningCode: "guard_warning", WarningMessage: "guard"},
		"EventError":            {Kind: aipapi.EventError, ErrorCode: "guard_error", ErrorMessage: "guard"},
		"EventResponseFinished": {Kind: aipapi.EventResponseFinished},
		"EventItem": {
			Kind: aipapi.EventItem,
			Item: &aipapi.Item{
				Kind:       aipapi.ItemKindCompaction,
				ID:         "cmp_guard",
				Status:     aipapi.ItemStatusCompleted,
				Compaction: &aipapi.CompactionItem{EncryptedContent: "enc:guard"},
			},
		},
		"EventAssistantImageRef": {Kind: aipapi.EventAssistantImageRef, AssistantRef: "guard-image-ref"},
		"EventAssistantFileRef":  {Kind: aipapi.EventAssistantFileRef, AssistantRef: "guard-file-ref"},
	}
}
