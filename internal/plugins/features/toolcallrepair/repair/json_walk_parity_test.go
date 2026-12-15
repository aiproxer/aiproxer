package repair

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	corejsonshape "github.com/aiproxer/aiproxer/internal/core/jsonshape"
	localjsonshape "github.com/aiproxer/aiproxer/internal/plugins/features/toolcallrepair/repair/jsonshape"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// TestWalkJSON_PreflightParityWithCoreOracle pins walkJSON's preflight-only mode
// against the core encoding/json token preflight oracle: same error kind,
// malformed reason, bounds and Result metrics. On success it also pins the
// plain and ordered DOMs against an independent encoding/json decode, so a
// walker decoding bug cannot hide behind walker-vs-walker agreement.
func TestWalkJSON_PreflightParityWithCoreOracle(t *testing.T) {
	t.Parallel()
	inputs := []string{
		``, `   ` + "\r\n\t  ", `{}`, `[]`, `12345`, `"hello world"`, `true`, `false`, `null`,
		`{"a":1,"b":"val","c":[1,2,3],"d":{"nested":true}}`,
		`{"a":1,"a":2}`, `{"outer":{"inner":{"x":1,"x":2}}}`,
		`{"a":1`, `[1,2,3`, `{"a":1,}`, `[1,]`, `[,1]`, `{,}`, `{"a":1,,}`,
		`{"a":1} trailing`, `{"a":1} tru`, `{"a":1} truex`, `{"a":1}{"b":2}`, `123 456`, `{"a":1}}`,
		`}`, `]`, `{"a":[1,2]}}`, `{"a":1]`, `[1,2}`, `01`, `[01]`, `{"a":01}`, `{"a":1.}`, `[-]`, `[1e]`, `[1e+]`, `[+1]`, `[.5]`, `truex`, `[truex]`, `nullx`, `{1}`, `{"a"}`, `{"a":}`, `{"a" 1}`, `{"a":1 "b":2}`, `[1 2]`,
		`{"a":"x`, `{"a":"\u12`, `[tru`, `{`, `[`, `{"a":`, `{"a":"\u00zz"}`, `{"s":"\x"}`, "{\"s\":\"a\x01b\"}",
		`{"s":"\ud83d\ude00"}`, `{"s":"\ud800"}`, `{"s":"\udc00"}`, `{"s":"\ud800\ud800\udc00"}`, `{"\ud800":"x"}`,
		`{"msg":"hello \"world\" / \\ \n \t \r"}`, `{"msg":"\u0048\u0065\u006c\u006c\u006f"}`, `{"n":1.23e4,"m":-5.67E-8}`,
		`{"n":123456789012345678901234567890}`, `{"🍎":"🍏"}`,
		`{"z":1,"\u007a":2}`, `"\uD800\uD800"`, `"\uD800\uD800\uDC00"`, `[[0,0],123456789]`, `[2222x]`, `[2222e+]`, `[0123]`, `truefalse`, `[[2`, `{"z":"bad`, `"🍎longer"`, `[] 2x`,
		`{"k":"` + strings.Repeat("x", 1000) + `"}`, `{"` + strings.Repeat("k", 1000) + `":1}`,
		"\"\xff\"", "{\"key\": \"invalid \xc0\xaf sequence\"}",
		strings.Repeat(`[`, 32) + `1` + strings.Repeat(`]`, 32),
		strings.Repeat(`[`, 33) + `1` + strings.Repeat(`]`, 33),
		parityWideObj(50), parityWideObj(1024), parityWideObj(1025),
		parityWideArr(50), parityWideArr(4096), parityWideArr(4097),
	}
	profiles := []struct {
		name      string
		coreLimit func() corejsonshape.Limits
		localFunc func() localjsonshape.Limits
	}{
		{"ToolSchemaLimits", corejsonshape.ToolSchemaLimits, localjsonshape.ToolSchemaLimits},
		{"ToolArgumentsLimits", corejsonshape.ToolArgumentsLimits, localjsonshape.ToolArgumentsLimits},
	}
	for _, profile := range profiles {
		t.Run(profile.name, func(t *testing.T) {
			t.Parallel()
			limits := profile.localFunc()
			coreLimits := profile.coreLimit()
			for i, input := range inputs {
				wantRes, wantErr := corejsonshape.PreflightWithContext(context.Background(), []byte(input), coreLimits)
				gotValue, gotRes, gotErr := walkJSON(context.Background(), []byte(input), limits, jsonWalkPreflight)
				label := fmt.Sprintf("input[%d]=%q", i, input)
				if gotValue != nil {
					t.Fatalf("%s: preflight mode materialized %T", label, gotValue)
				}
				if (wantErr == nil) != (gotErr == nil) {
					t.Fatalf("%s: error presence mismatch: got=%v want=%v", label, gotErr, wantErr)
				}
				if wantErr == nil {
					if gotRes != wantRes {
						t.Fatalf("%s: Result got=%+v want=%+v", label, gotRes, wantRes)
					}
					plain, _, plainErr := walkJSON(context.Background(), []byte(input), limits, jsonWalkPlain)
					ordered, _, orderedErr := walkJSON(context.Background(), []byte(input), limits, jsonWalkOrdered)
					if plainErr != nil || orderedErr != nil {
						t.Fatalf("%s: plain/ordered modes diverged from preflight success: plain=%v ordered=%v", label, plainErr, orderedErr)
					}
					plainFromOrdered := orderedToPlain(ordered)
					if !reflect.DeepEqual(plainFromOrdered, plain) {
						t.Fatalf("%s: plain DOM %#v != ordered DOM converted %#v", label, plain, plainFromOrdered)
					}
					dec := json.NewDecoder(strings.NewReader(input))
					dec.UseNumber()
					var want any
					if err := dec.Decode(&want); err != nil {
						t.Fatalf("%s: encoding/json decode: %v", label, err)
					}
					if !reflect.DeepEqual(plain, want) {
						t.Fatalf("%s: plain DOM %#v != encoding/json DOM %#v", label, plain, want)
					}
					continue
				}
				gotJE, gotOK := errors.AsType[*localjsonshape.Error](gotErr)
				wantJE, wantOK := errors.AsType[*corejsonshape.Error](wantErr)
				if !gotOK || !wantOK {
					t.Fatalf("%s: non-shape error: got=%T(%v) want=%T(%v)", label, gotErr, gotErr, wantErr, wantErr)
				}
				if gotJE.Kind != wantJE.Kind || gotJE.Reason != wantJE.Reason || gotJE.Limit != wantJE.Limit || gotJE.Value != wantJE.Value || gotJE.Msg != wantJE.Msg {
					t.Fatalf("%s: shape error got=%+v want=%+v", label, *gotJE, *wantJE)
				}
			}
		})
	}
}

func TestWalkJSON_CanceledContextParity(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, wantErr := corejsonshape.PreflightWithContext(ctx, []byte(`{"a":1}`), corejsonshape.ToolArgumentsLimits())
	_, _, gotErr := walkJSON(ctx, []byte(`{"a":1}`), localjsonshape.ToolArgumentsLimits(), jsonWalkPreflight)
	if wantErr == nil || gotErr == nil {
		t.Fatalf("expected both canceled: got=%v want=%v", gotErr, wantErr)
	}
	if localjsonshape.Classify(gotErr) != localjsonshape.KindCanceled || !errors.Is(gotErr, context.Canceled) {
		t.Fatalf("gotErr=%v kind=%q want canceled with cause", gotErr, localjsonshape.Classify(gotErr))
	}
}

func orderedToPlain(v any) any {
	switch t := v.(type) {
	case orderedObject:
		out := make(map[string]any, len(t.keys))
		for _, k := range t.keys {
			out[k] = orderedToPlain(t.values[k])
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, el := range t {
			out[i] = orderedToPlain(el)
		}
		return out
	case json.Number:
		return jsoncodec.Number(t)
	default:
		return v
	}
}

func parityWideObj(n int) string {
	var b strings.Builder
	b.WriteByte('{')
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"k%d":%d`, i, i)
	}
	b.WriteByte('}')
	return b.String()
}

func parityWideArr(n int) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `%d`, i)
	}
	b.WriteByte(']')
	return b.String()
}
