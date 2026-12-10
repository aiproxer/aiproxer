//go:build !jsoncodec_stdlib

package jsoncodec

import (
	"reflect"
	"testing"
	"time"
)

func TestGoccyTarget(t *testing.T) {
	t.Parallel()

	type reusable struct{ N int }
	type nested struct {
		Values map[string]int
	}
	type stringTag struct {
		N int `json:",string"`
	}
	type customUnmarshaler struct {
		When time.Time
	}
	type interfaceField struct {
		V any
	}

	zeroReusable := reusable{}
	nonzeroReusable := reusable{N: 1}
	var nilMap map[string]int
	initializedEmptyMap := map[string]int{}
	nonzeroMap := map[string]int{"a": 1}
	var nilSlice []int
	emptySlice := []int{}
	var nilInterface any
	var heldInterface any = 5
	var nilPointer *reusable

	tests := []struct {
		name string
		v    any
		want bool
	}{
		{"nil destination", nil, false},
		{"non-pointer destination", reusable{}, false},
		{"nil pointer destination", (*reusable)(nil), false},
		{"typed nil pointer", nilPointer, false},
		{"zero struct", &zeroReusable, true},
		{"non-zero struct", &nonzeroReusable, false},
		{"zero float", new(float64), true},
		{"nil map", &nilMap, true},
		{"initialized empty map", &initializedEmptyMap, false},
		{"non-zero map", &nonzeroMap, false},
		{"nil slice", &nilSlice, true},
		{"empty slice", &emptySlice, false},
		{"nil interface pointer", &nilInterface, true},
		{"interface pointer holding a value", &heldInterface, false},
		{"unsupported map key", &map[float64]int{}, false},
		{"custom unmarshaler field", &customUnmarshaler{}, false},
		{"string tag field", &stringTag{}, false},
		{"zero nested map", &nested{}, true},
		{"reused nested map", &nested{Values: map[string]int{}}, false},
		{"interface field", &interfaceField{}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := goccyTarget(tc.v)
			if ok != tc.want {
				t.Fatalf("goccyTarget(%T) eligible = %v, want %v", tc.v, ok, tc.want)
			}
			if ok && got.Type() != reflect.TypeOf(tc.v).Elem() {
				t.Fatalf("goccyTarget(%T) element type = %v, want %v", tc.v, got.Type(), reflect.TypeOf(tc.v).Elem())
			}
		})
	}
}
