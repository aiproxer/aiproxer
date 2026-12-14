package repair

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	corejsonshape "github.com/aiproxer/aiproxer/internal/core/jsonshape"
	"github.com/aiproxer/aiproxer/internal/plugins/features/toolcallrepair/repair/jsonshape"
)

func TestWalkJSON_LimitsEnforcement(t *testing.T) {
	t.Parallel()

	t.Run("max_bytes", func(t *testing.T) {
		t.Parallel()
		limits := jsonshape.ToolArgumentsLimits()
		limits.MaxBytes = 10
		_, _, err := walkJSON(context.Background(), []byte(`{"toolong":1}`), limits, jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindTooLarge)
	})
	t.Run("max_depth", func(t *testing.T) {
		t.Parallel()
		limits := jsonshape.ToolArgumentsLimits()
		limits.MaxDepth = 3
		_, _, err := walkJSON(context.Background(), []byte(`{"a":{"b":{"c":{"d":1}}}}`), limits, jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindTooDeep)
	})
	t.Run("max_tokens", func(t *testing.T) {
		t.Parallel()
		limits := jsonshape.ToolArgumentsLimits()
		limits.MaxTokens = 5
		_, _, err := walkJSON(context.Background(), []byte(`[1,2,3,4,5,6,7,8]`), limits, jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindTooManyTokens)
	})
	t.Run("max_array_elems", func(t *testing.T) {
		t.Parallel()
		limits := jsonshape.ToolArgumentsLimits()
		limits.MaxArrayElems = 3
		_, _, err := walkJSON(context.Background(), []byte(`[1,2,3,4]`), limits, jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindTooManyItems)
	})
	t.Run("max_object_keys", func(t *testing.T) {
		t.Parallel()
		limits := jsonshape.ToolArgumentsLimits()
		limits.MaxObjectKeys = 2
		_, _, err := walkJSON(context.Background(), []byte(`{"a":1,"b":2,"c":3}`), limits, jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindTooManyItems)
	})
	t.Run("max_key_bytes", func(t *testing.T) {
		t.Parallel()
		limits := jsonshape.ToolArgumentsLimits()
		limits.MaxKeyBytes = 5
		_, _, err := walkJSON(context.Background(), []byte(`{"longkeyname":1}`), limits, jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindKeyTooLong)
	})
	t.Run("max_string_bytes", func(t *testing.T) {
		t.Parallel()
		limits := jsonshape.ToolArgumentsLimits()
		limits.MaxStringBytes = 5
		_, _, err := walkJSON(context.Background(), []byte(`{"k":"toolongstring"}`), limits, jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindStringTooLong)
	})
	t.Run("max_number_bytes", func(t *testing.T) {
		t.Parallel()
		limits := jsonshape.ToolArgumentsLimits()
		limits.MaxNumberBytes = 5
		_, _, err := walkJSON(context.Background(), []byte(`{"k":123456789}`), limits, jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindNumberTooLong)
	})
	t.Run("duplicate_names", func(t *testing.T) {
		t.Parallel()
		limits := jsonshape.ToolArgumentsLimits()
		limits.RejectDuplicateNames = true
		_, _, err := walkJSON(context.Background(), []byte(`{"dup":1,"dup":2}`), limits, jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindDuplicateName)
	})
	t.Run("invalid_utf8", func(t *testing.T) {
		t.Parallel()
		_, _, err := walkJSON(context.Background(), []byte("{\"key\": \"\xff\"}"), jsonshape.ToolArgumentsLimits(), jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindInvalidUTF8)
	})
	t.Run("empty_body", func(t *testing.T) {
		t.Parallel()
		_, _, err := walkJSON(context.Background(), []byte("   \n\t  "), jsonshape.ToolArgumentsLimits(), jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindMalformed)
	})
	t.Run("trailing_data", func(t *testing.T) {
		t.Parallel()
		_, _, err := walkJSON(context.Background(), []byte(`{"a":1} trailing`), jsonshape.ToolArgumentsLimits(), jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindMalformed)
	})
	t.Run("incomplete_body", func(t *testing.T) {
		t.Parallel()
		_, _, err := walkJSON(context.Background(), []byte(`{"a":`), jsonshape.ToolArgumentsLimits(), jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindMalformed)
	})
	t.Run("unexpected_closing", func(t *testing.T) {
		t.Parallel()
		_, _, err := walkJSON(context.Background(), []byte(`}`), jsonshape.ToolArgumentsLimits(), jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindMalformed)
	})
	t.Run("object_value_without_key", func(t *testing.T) {
		t.Parallel()
		_, _, err := walkJSON(context.Background(), []byte(`{1}`), jsonshape.ToolArgumentsLimits(), jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindMalformed)
	})
	t.Run("canceled_context", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err := walkJSON(ctx, []byte(`{"a":1}`), jsonshape.ToolArgumentsLimits(), jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindCanceled)
	})
	t.Run("deadline_exceeded", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		_, _, err := walkJSON(ctx, []byte(`{"a":1}`), jsonshape.ToolArgumentsLimits(), jsonWalkPreflight)
		assertWalkKind(t, err, jsonshape.KindCanceled)
	})
}

func TestWalkJSON_ErrorDoesNotLeakPayload(t *testing.T) {
	t.Parallel()
	for _, payload := range []string{`{"secret_key_name":1}`, `{"s":"secret_value"}`, "{\"s\":\"\xffsecret\"}", `{"dup":1,"dup":2}`} {
		for _, mode := range []jsonWalkMode{jsonWalkPreflight, jsonWalkPlain, jsonWalkOrdered} {
			_, _, err := walkJSON(context.Background(), []byte(payload), jsonshape.ToolArgumentsLimits(), mode)
			if err == nil {
				continue
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("mode=%v payload=%q: error leaks payload: %v", mode, payload, err)
			}
		}
	}
}

func assertWalkKind(t *testing.T, err error, want jsonshape.Kind) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error of kind %q, got nil", want)
	}
	if got := jsonshape.Classify(err); got != want {
		t.Fatalf("expected error kind %q, got %q (err: %v)", want, got, err)
	}
}

func FuzzWalkJSONPreflight(f *testing.F) {
	for _, seed := range []string{
		`{"x":1}`, `{`, `[[[[[[[[[[0]]]]]]]]]]`, `[` + strings.Repeat(`1,`, 128) + `1]`,
		`"` + strings.Repeat(`a`, 4096) + `"`, `{"a":1,"a":2}`, `123456789012345678901234567890`,
		"\"\xff\"", `{}{}`, `null`, `{"outer":{"x":1,"x":2}}`, `[1,2,3]`,
		`{"🍎":1}`, `{"z":1,"\u007a":2}`, `[[0,0],123456789]`, `"\uD800\uD800\uDC00"`, `[2222e+]`, `1 2`, `} `,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 4096 {
			t.Skip()
		}
		for _, limits := range []jsonshape.Limits{jsonshape.ToolSchemaLimits(), jsonshape.ToolArgumentsLimits()} {
			for _, mode := range []jsonWalkMode{jsonWalkPreflight, jsonWalkPlain, jsonWalkOrdered} {
				value, result, err := walkJSON(context.Background(), data, limits, mode)
				if mode == jsonWalkPreflight {
					wantRes, wantErr := corejsonshape.PreflightWithContext(context.Background(), data, limits)
					if (wantErr == nil) != (err == nil) {
						t.Fatalf("preflight mismatch for %q: got err=%v want err=%v", data, err, wantErr)
					}
					if wantErr == nil {
						if result != wantRes {
							t.Fatalf("preflight result mismatch for %q: got=%+v want=%+v", data, result, wantRes)
						}
					} else {
						gotJE, gotOK := errors.AsType[*jsonshape.Error](err)
						wantJE, wantOK := errors.AsType[*jsonshape.Error](wantErr)
						if !gotOK || !wantOK {
							t.Fatalf("preflight non-shape error for %q: got=%T(%v) want=%T(%v)", data, err, err, wantErr, wantErr)
						}
						if gotJE.Kind != wantJE.Kind || gotJE.Reason != wantJE.Reason || gotJE.Limit != wantJE.Limit || gotJE.Value != wantJE.Value || gotJE.Msg != wantJE.Msg {
							t.Fatalf("preflight shape error mismatch for %q: got=%+v want=%+v", data, *gotJE, *wantJE)
						}
					}
				}
				if err != nil {
					msg := err.Error()
					if strings.Contains(msg, "\xff") {
						t.Fatalf("mode=%v: error appears to leak invalid UTF-8 payload: %q", mode, msg)
					}
					continue
				}
				if !json.Valid(data) {
					t.Fatalf("mode=%v: walk succeeded but encoding/json.Valid returned false", mode)
				}
				if result.Bytes != len(data) || result.Tokens <= 0 || result.MaxDepth < 0 {
					t.Fatalf("mode=%v: unexpected result: %+v", mode, result)
				}
				if mode == jsonWalkPreflight && value != nil {
					t.Fatalf("preflight mode materialized %T", value)
				}
				if mode != jsonWalkPreflight && value == nil && strings.TrimSpace(string(data)) != "null" {
					t.Fatalf("mode=%v: materialized nil for non-null input %q", mode, data)
				}
				if mode != jsonWalkPreflight {
					dec := json.NewDecoder(bytes.NewReader(data))
					dec.UseNumber()
					var want any
					if derr := dec.Decode(&want); derr != nil {
						t.Fatalf("mode=%v: encoding/json decode of walker-accepted %q: %v", mode, data, derr)
					}
					got := value
					if mode == jsonWalkOrdered {
						got = orderedToPlain(value)
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("mode=%v: DOM mismatch for %q: got %#v want %#v", mode, data, got, want)
					}
				}
			}
		}
	})
}
