package jsoncodec_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func TestUnmarshalErrorContract(t *testing.T) {
	for _, input := range []string{`{"N":"bad"}`, `{"N":`, `{"N":1} false`} {
		t.Run(input, func(t *testing.T) {
			type value struct{ N int }
			var got, want value
			actual := jsoncodec.Unmarshal([]byte(input), &got)
			expected := json.Unmarshal([]byte(input), &want)
			if actual == nil || expected == nil {
				t.Fatalf("got %v, want %v", actual, expected)
			}
			if reflect.TypeOf(actual) != reflect.TypeOf(expected) || actual.Error() != expected.Error() {
				t.Fatalf("got %T %v; want %T %v", actual, actual, expected, expected)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("partial state got %+v want %+v", got, want)
			}
		})
	}
}

func TestMarshalUnsupportedTypeContract(t *testing.T) {
	_, err := jsoncodec.Marshal(map[string]any{"bad": make(chan int)})
	var cause *json.UnsupportedTypeError
	if !errors.As(err, &cause) || cause.Type != reflect.TypeFor[chan int]() {
		t.Fatalf("unsupported type cause = %T %v", err, err)
	}
}

func TestDecoderErrorContract(t *testing.T) {
	dec := jsoncodec.NewDecoder(strings.NewReader(`{"N":"bad"}`))
	var value struct{ N int }
	err := dec.Decode(&value)
	var cause *json.UnmarshalTypeError
	if !errors.As(err, &cause) {
		t.Fatalf("decode cause = %T %v", err, err)
	}
}
