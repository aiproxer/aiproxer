package jsoncodec_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func TestStringTagAcceptanceMatchesStdlib(t *testing.T) {
	for _, input := range []string{`{"F":"NaN"}`, `{"F":"Inf"}`, `{"F":"Infinity"}`, `{"F":"+1"}`, `{"F":"1.5"}`, `{"N":"+1"}`, `{"N":"1"}`} {
		for _, decode := range []struct {
			name string
			call func([]byte, any) error
		}{{"general", jsoncodec.Unmarshal}, {"validated", jsoncodec.UnmarshalValidated}} {
			t.Run(decode.name+input, func(t *testing.T) {
				type record struct {
					F float64 `json:",string"`
					N int64   `json:",string"`
				}
				var got, want record
				ge := decode.call([]byte(input), &got)
				we := json.Unmarshal([]byte(input), &want)
				if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(ge, we) {
					t.Fatalf("got %#v (%T %v); want %#v (%T %v)", got, ge, ge, want, we, we)
				}
			})
		}
	}
}

func TestUnsupportedMapKeyAcceptanceMatchesStdlib(t *testing.T) {
	for _, input := range []string{`{"1.5":3}`, `{}`, `null`} {
		for _, decode := range []func([]byte, any) error{jsoncodec.Unmarshal, jsoncodec.UnmarshalValidated} {
			var got, want map[float64]int
			ge := decode([]byte(input), &got)
			we := json.Unmarshal([]byte(input), &want)
			if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(ge, we) {
				t.Fatalf("input=%q: got %#v (%T %v); want %#v (%T %v)", input, got, ge, ge, want, we, we)
			}
		}
	}
}
