package openresponses

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestJSONStringEncodedLenMatchesMarshal characterizes the hand-written encoded
// length against encoding/json itself for every escaping class the accounting
// treats specially: plain ASCII, short escapes, \u00XX control escapes, the
// HTML-safe escapes Marshal applies by default, invalid UTF-8, and the always
// escaped line/paragraph separators.
func TestJSONStringEncodedLenMatchesMarshal(t *testing.T) {
	t.Parallel()
	cases := []string{
		"",
		"plain ascii delta",
		"quote:\" backslash:\\",
		"<tag> & ampersand",
		"\b\f\n\r\t",
		"\x00\x01\x1f",
		"\u2028\u2029",
		"unicode ünïcode — em dash 😀",
		"mixed <a & b> with \"quotes\" and \u2028",
		"invalid utf8: \xff\xfe",
		"invalid utf8 after valid rune: é\xff",
	}
	for _, value := range cases {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("json.Marshal(%q): %v", value, err)
		}
		want := len(encoded) - 2 // exclude the surrounding quotes
		if got := jsonStringEncodedLen(value); got != want {
			t.Fatalf("jsonStringEncodedLen(%q) = %d, want %d (Marshal: %s)", value, got, want, encoded)
		}
	}
}

// TestReserveEncodedDeltaChargesMarshalLength pins that the state machine
// resource accounting keeps charging exactly what it used to charge: the JSON
// encoded payload length of each delta, without the surrounding quotes.
func TestReserveEncodedDeltaChargesMarshalLength(t *testing.T) {
	t.Parallel()
	sm := NewStateMachine(EnvelopeMetadata{ResponseID: "resp_reserve"}, aipapi.GenerationOptions{})
	if _, err := sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventResponseStarted}); err != nil {
		t.Fatal(err)
	}
	delta := "mixed <a & b> with \"quotes\" and \u2028 plus ünïcode"
	encoded, err := json.Marshal(delta)
	if err != nil {
		t.Fatal(err)
	}
	before := sm.resourceBytes
	if err := sm.reserveEncodedDelta(delta); err != nil {
		t.Fatal(err)
	}
	if got, want := sm.resourceBytes-before, len(encoded)-2; got != want {
		t.Fatalf("reserved %d bytes, want %d (encoded %s)", got, want, encoded)
	}
	emptyBefore := sm.resourceBytes
	if err := sm.reserveEncodedDelta(""); err != nil {
		t.Fatal(err)
	}
	if sm.resourceBytes != emptyBefore {
		t.Fatalf("empty delta changed accounting: %d -> %d", emptyBefore, sm.resourceBytes)
	}
}
