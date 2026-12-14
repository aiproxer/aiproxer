package openairesponses

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const textDeltaEvent = "response.output_text.delta"

func TestScanPlainResponsesTextDelta_Accepted(t *testing.T) {
	t.Parallel()
	typical := `{"type":"response.output_text.delta","sequence_number":1,"item_id":"m1","output_index":0,"content_index":0,"delta":"0123abcd"}`
	cases := []struct {
		frame  string
		header string
		want   string
	}{
		{typical, textDeltaEvent, "0123abcd"},
		{typical, "", "0123abcd"},
		// Field order is irrelevant.
		{`{"delta":"reordered","content_index":0,"item_id":"m1","type":"response.output_text.delta","output_index":0,"sequence_number":9}`, "", "reordered"},
		// logprobs absent, null, or empty are inert (mapper never reads it).
		{`{"type":"response.output_text.delta","delta":"lp","item_id":"m1","output_index":0,"content_index":0,"sequence_number":1,"logprobs":null}`, "", "lp"},
		{`{"type":"response.output_text.delta","delta":"lp","item_id":"m1","output_index":0,"content_index":0,"sequence_number":1,"logprobs":[]}`, "", "lp"},
		{`{"type":"response.output_text.delta","delta":"lp","item_id":"m1","output_index":0,"content_index":0,"sequence_number":1,"logprobs":[ ]}`, textDeltaEvent, "lp"},
		// Raw unicode delta and item_id, negative indexes (int64-valid, ignored).
		{"{\"type\":\"response.output_text.delta\",\"delta\":\"héllo → 世界 🚀\",\"item_id\":\"msg_é\",\"output_index\":-1,\"content_index\":0,\"sequence_number\":-5}", "", "héllo → 世界 🚀"},
		// Empty item_id still validates as the lean string field does.
		{`{"type":"response.output_text.delta","delta":"x","item_id":"","output_index":0,"content_index":0,"sequence_number":1}`, "", "x"},
		// Whitespace everywhere, plus the joined-frame trailing newline.
		{"{\n \"type\" : \"response.output_text.delta\",\n \"delta\" : \"ws\", \"item_id\" : \"m\", \"output_index\" : 0, \"content_index\" : 0, \"sequence_number\" : 1\n}\n", "", "ws"},
		// Long plain delta.
		{`{"type":"response.output_text.delta","delta":"` + strings.Repeat("abcd ", 2000) + `","item_id":"m","output_index":0,"content_index":0,"sequence_number":1}`, "", strings.Repeat("abcd ", 2000)},
	}
	for _, tc := range cases {
		got, ok := scanPlainResponsesTextDelta([]byte(tc.frame), tc.header)
		if !ok {
			t.Errorf("scan(header=%q) rejected accepted frame %.60q", tc.header, tc.frame)
			continue
		}
		if got != tc.want {
			t.Errorf("scan %.60q = %q, want %q", tc.frame, got, tc.want)
		}
		var w leanOutputTextDelta
		if err := jsoncodec.Unmarshal([]byte(tc.frame), &w); err != nil {
			t.Fatalf("lean decode of accepted frame %.60q: %v", tc.frame, err)
		}
		if w.Type != textDeltaEvent || w.Delta != got || len(w.Error) != 0 {
			t.Errorf("lean decode of %.60q differs: %+v", tc.frame, w)
		}
	}
}

func TestScanPlainResponsesTextDelta_Rejected(t *testing.T) {
	t.Parallel()
	full := func(delta string) string {
		return `{"type":"response.output_text.delta","delta":` + delta + `,"item_id":"m1","output_index":0,"content_index":0,"sequence_number":1}`
	}
	cases := []struct{ frame, header string }{
		{``, ""},
		{`{}`, ""},
		{`{"type":"response.output_text.delta","delta":"x"}`, ""}, // missing scalars
		{full(`""`), ""}, // empty delta
		{full(`null`), ""},
		{full(`123`), ""},
		{full(`["x"]`), ""},
		// Missing each required scalar in turn.
		{`{"delta":"x","item_id":"m","output_index":0,"content_index":0,"sequence_number":1}`, ""},
		{`{"type":"response.output_text.delta","item_id":"m","output_index":0,"content_index":0,"sequence_number":1}`, ""},
		{`{"type":"response.output_text.delta","delta":"x","output_index":0,"content_index":0,"sequence_number":1}`, ""},
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m","content_index":0,"sequence_number":1}`, ""},
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":0,"sequence_number":1}`, ""},
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":0,"content_index":0}`, ""},
		// Wrong scalar types (lean struct would reject into the union path).
		{`{"type":"response.output_text.delta","delta":"x","item_id":7,"output_index":0,"content_index":0,"sequence_number":1}`, ""},
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":"0","content_index":0,"sequence_number":1}`, ""},
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":0.5,"content_index":0,"sequence_number":1}`, ""},
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":1e3,"content_index":0,"sequence_number":1}`, ""},
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":01,"content_index":0,"sequence_number":1}`, ""},
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":9223372036854775808,"content_index":0,"sequence_number":1}`, ""},
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":0,"content_index":0,"sequence_number":true}`, ""},
		// Type must echo the dispatch exactly; lying headers reject.
		{`{"type":"response.created","delta":"x","item_id":"m","output_index":0,"content_index":0,"sequence_number":1}`, ""},
		{`{"type":"response.created","delta":"x","item_id":"m","output_index":0,"content_index":0,"sequence_number":1}`, textDeltaEvent},
		{full(`"x"`), "response.created"},
		{full(`"x"`), "response.output_text.done"},
		// logprobs only inert as null/[].
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":0,"content_index":0,"sequence_number":1,"logprobs":[{"token":"x"}]}`, ""},
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":0,"content_index":0,"sequence_number":1,"logprobs":{}}`, ""},
		// Any error key rejects (fallback reproduces the stream-error probe).
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":0,"content_index":0,"sequence_number":1,"error":null}`, ""},
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":0,"content_index":0,"sequence_number":1,"error":{"message":"boom"}}`, textDeltaEvent},
		// Unknown keys.
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":0,"content_index":0,"sequence_number":1,"obfuscation":"z"}`, ""},
		{`{"type":"response.output_text.delta","Delta":"x","item_id":"m","output_index":0,"content_index":0,"sequence_number":1}`, ""},
		// Escapes anywhere reject.
		{full(`"a\nb"`), ""},
		{full(`"a\"b"`), ""},
		{full(`"a\\b"`), ""},
		{full(`"a\u0041b"`), ""},
		{full(`"a\ud83d\ude00b"`), ""},
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m\n1","output_index":0,"content_index":0,"sequence_number":1}`, ""},
		// Duplicate keys.
		{`{"type":"response.output_text.delta","delta":"a","delta":"b","item_id":"m","output_index":0,"content_index":0,"sequence_number":1}`, ""},
		{`{"type":"response.output_text.delta","type":"response.output_text.delta","delta":"x","item_id":"m","output_index":0,"content_index":0,"sequence_number":1}`, ""},
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":0,"output_index":1,"content_index":0,"sequence_number":1}`, ""},
		// Malformed.
		{`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":0,"content_index":0,"sequence_number":1`, ""},
		{full(`"x"`) + ` trailing`, ""},
		{full(`"x"`) + ` {}`, ""},
		{`{"type":"response.output_text.delta","delta":"x",}`, ""},
		{"{\"type\":\"response.output_text.delta\",\"delta\":\"a\xff\",\"item_id\":\"m\",\"output_index\":0,\"content_index\":0,\"sequence_number\":1}", ""},
		{"{\"type\":\"response.output_text.delta\",\"delta\":\"a\x01b\",\"item_id\":\"m\",\"output_index\":0,\"content_index\":0,\"sequence_number\":1}", ""},
	}
	for _, tc := range cases {
		if got, ok := scanPlainResponsesTextDelta([]byte(tc.frame), tc.header); ok {
			t.Errorf("scan(header=%q) accepted rejected frame %q -> %q", tc.header, tc.frame, got)
		}
	}
}

// TestScanPlainResponsesTextDelta_DifferentialRandomized feeds randomized
// plain frames (shuffled field order) to the scanner and the lean decoder.
func TestScanPlainResponsesTextDelta_DifferentialRandomized(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(0x3131, 11))
	alphabet := []rune("abcXYZ 09é→世界🚀.,;:!?()[]{}<>/-_")
	plain := func(max int) string {
		n := rng.IntN(max) + 1
		var b strings.Builder
		for range n {
			b.WriteRune(alphabet[rng.IntN(len(alphabet))])
		}
		return b.String()
	}
	for iter := range 600 {
		delta := plain(80)
		itemID := "msg_" + plain(6)
		outputIndex := rng.Int64N(100)
		contentIndex := rng.Int64N(4)
		seq := rng.Int64N(100000)
		members := []string{
			`"type":"response.output_text.delta"`,
			fmt.Sprintf(`"delta":"%s"`, delta),
			fmt.Sprintf(`"item_id":"%s"`, itemID),
			fmt.Sprintf(`"output_index":%d`, outputIndex),
			fmt.Sprintf(`"content_index":%d`, contentIndex),
			fmt.Sprintf(`"sequence_number":%d`, seq),
		}
		switch rng.IntN(3) {
		case 0: // absent
		case 1:
			members = append(members, `"logprobs":null`)
		case 2:
			members = append(members, `"logprobs":[]`)
		}
		rng.Shuffle(len(members), func(i, j int) { members[i], members[j] = members[j], members[i] })
		frame := "{" + strings.Join(members, ",") + "}"
		header := ""
		if rng.IntN(2) == 0 {
			header = textDeltaEvent
		}
		got, ok := scanPlainResponsesTextDelta([]byte(frame), header)
		if !ok {
			t.Fatalf("iter %d: scanner rejected plain frame %s (header %q)", iter, frame, header)
		}
		var w leanOutputTextDelta
		if err := jsoncodec.Unmarshal([]byte(frame), &w); err != nil {
			t.Fatalf("iter %d: lean decode: %v", iter, err)
		}
		if got != w.Delta || got != delta || w.ItemID != itemID ||
			w.OutputIndex != outputIndex || w.ContentIndex != contentIndex || w.SequenceNumber != seq {
			t.Fatalf("iter %d: scanner %q lean %+v mismatch", iter, got, w)
		}
	}
}

// TestFlatDeltaResponsesStreamEquivalence drives full SSE bodies mixing
// scanned, lean-decoded, and adversarial frames and requires the canonical
// sequence the pre-scanner paths produce (no synthetic terminal on EOF).
func TestFlatDeltaResponsesStreamEquivalence(t *testing.T) {
	t.Parallel()
	plain := func(text string, header bool) string {
		data := fmt.Sprintf("data: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"item_id\":\"m1\",\"output_index\":0,\"content_index\":0,\"delta\":\"%s\"}\n\n", text)
		if header {
			return "event: response.output_text.delta\n" + data
		}
		return data
	}
	body := plain("one", true) +
		plain("two", false) +
		// Escaped delta: scanner rejects, lean path decodes.
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":3,\"item_id\":\"m1\",\"output_index\":0,\"content_index\":0,\"delta\":\"esc\\nlated\"}\n\n" +
		// Duplicate delta keys: scanner rejects, lean decoder last-wins.
		"data: {\"type\":\"response.output_text.delta\",\"sequence_number\":4,\"item_id\":\"m1\",\"output_index\":0,\"content_index\":0,\"delta\":\"first\",\"delta\":\"second\"}\n\n" +
		// Function-args delta: lean path buffers args, emits no event here.
		"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"sequence_number\":5,\"item_id\":\"fc_1\",\"output_index\":1,\"delta\":\"{\\\"city\\\":\\\"NYC\\\"}\"}\n\n" +
		plain("three", true) +
		"data: [DONE]\n\n"
	st := leanResponsesStream(t, body)
	events, err := drainResponsesEvents(t, st)
	if err != io.EOF {
		t.Fatalf("drain err = %v, want EOF (no synthetic terminal)", err)
	}
	wantKinds := []aipapi.EventKind{
		aipapi.EventResponseStarted, aipapi.EventMessageStarted,
		aipapi.EventTextDelta, aipapi.EventTextDelta, aipapi.EventTextDelta,
		aipapi.EventTextDelta, aipapi.EventTextDelta,
	}
	if got := eventKinds(events); fmt.Sprint(got) != fmt.Sprint(wantKinds) {
		t.Fatalf("kinds = %v, want %v", got, wantKinds)
	}
	var text strings.Builder
	for _, ev := range events {
		if ev.Kind == aipapi.EventTextDelta {
			text.WriteString(ev.Delta)
		}
	}
	if want := "onetwoesc\nlatedsecondthree"; text.String() != want {
		t.Fatalf("text = %q, want %q", text.String(), want)
	}
	if !st.eventMapper().SawTextDelta() {
		t.Fatal("mapper did not record text delta")
	}
	_ = st.Close()
}

func TestFlatDeltaResponsesStreamErrorFrameFallsBack(t *testing.T) {
	t.Parallel()
	body := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"item_id\":\"m1\",\"output_index\":0,\"content_index\":0,\"delta\":\"before\"}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":2,\"item_id\":\"m1\",\"output_index\":0,\"content_index\":0,\"delta\":\"never\",\"error\":{\"message\":\"boom\"}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":3,\"item_id\":\"m1\",\"output_index\":0,\"content_index\":0,\"delta\":\"after\"}\n\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	events, err := drainResponsesEvents(t, st)
	if err == nil || err == io.EOF {
		t.Fatalf("err = %v, want stream error", err)
	}
	var text strings.Builder
	for _, ev := range events {
		if ev.Kind == aipapi.EventTextDelta {
			text.WriteString(ev.Delta)
		}
	}
	if text.String() != "before" {
		t.Fatalf("text = %q, want only pre-error delta", text.String())
	}
	// The terminal error is sticky through the source finish.
	if _, err2 := st.Recv(context.Background()); err2 == nil || err2.Error() != err.Error() {
		t.Fatalf("sticky err = %v, want %v", err2, err)
	}
}

func FuzzScanPlainResponsesTextDelta(f *testing.F) {
	for _, seed := range []string{
		`{"type":"response.output_text.delta","sequence_number":1,"item_id":"m1","output_index":0,"content_index":0,"delta":"hello"}`,
		`{"type":"response.output_text.delta","delta":"héllo 🚀","item_id":"m","output_index":0,"content_index":0,"sequence_number":1,"logprobs":[]}`,
		`{"type":"response.output_text.delta","delta":"esc\naped","item_id":"m","output_index":0,"content_index":0,"sequence_number":1}`,
		`{"type":"response.output_text.delta","delta":"a","delta":"b","item_id":"m","output_index":0,"content_index":0,"sequence_number":1}`,
		`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":0,"content_index":0,"sequence_number":1,"error":{"message":"boom"}}`,
		`{"type":"response.function_call_arguments.delta","delta":"x","item_id":"m","output_index":0,"sequence_number":1}`,
		`{"type":"response.output_text.delta","delta":"` + "\xff\xfe" + `","item_id":"m","output_index":0,"content_index":0,"sequence_number":1}`,
		`{"type":"response.output_text.delta","delta":"x","item_id":"m","output_index":9223372036854775808,"content_index":0,"sequence_number":1}`,
		`not json`,
	} {
		f.Add([]byte(seed), byte(0))
		f.Add([]byte(seed), byte(1))
		f.Add([]byte(seed), byte(2))
	}
	events := []string{"", textDeltaEvent, "response.created"}
	f.Fuzz(func(t *testing.T, data []byte, headerSel byte) {
		eventName := events[int(headerSel)%len(events)]
		text, ok := scanPlainResponsesTextDelta(data, eventName)
		if !ok {
			return
		}
		if eventName == "response.created" {
			t.Fatalf("scanner accepted frame under wrong header %q: %q", eventName, data)
		}
		var w leanOutputTextDelta
		if err := jsoncodec.Unmarshal(data, &w); err != nil {
			t.Fatalf("scanner accepted frame lean decode rejects: %v\n%q", err, data)
		}
		if w.Type != textDeltaEvent || w.Delta != text || len(w.Error) != 0 {
			t.Fatalf("lean decode of accepted frame differs: %+v vs %q\n%q", w, text, data)
		}
	})
}
