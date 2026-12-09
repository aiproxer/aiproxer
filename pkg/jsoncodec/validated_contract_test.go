package jsoncodec_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func TestValidatedUnmarshalPreservesContracts(t *testing.T) {
	type inner struct{ N int }
	type outer struct{ Values []inner }
	for _, input := range []string{
		`{"Values":[{"N":2},{"N":"bad"}]}`,
		`{"Values":[{"N":2}]} false`,
		`{"Values":[{"N":2},{"N":`,
		`{"VALUES":[{"n":1}],"Values":null}`,
	} {
		var got, want outer
		ge := jsoncodec.UnmarshalValidated([]byte(input), &got)
		we := json.Unmarshal([]byte(input), &want)
		if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(ge, we) {
			t.Fatalf("input=%q: got %#v (%T %v); want %#v (%T %v)", input, got, ge, ge, want, we, we)
		}
	}
	var value observedDecode
	err := jsoncodec.UnmarshalValidated([]byte("{}"), &value)
	if err != errCallbackFailure || value.calls != 1 || value.receiver != &value {
		t.Fatalf("callback count=%d receiver=%p destination=%p error=%v", value.calls, value.receiver, &value, err)
	}
}
