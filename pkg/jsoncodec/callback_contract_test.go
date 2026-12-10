package jsoncodec_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

var errCallbackFailure = errors.New("callback failed")

type failingText struct{ calls *int }

func (v failingText) MarshalText() ([]byte, error) { *v.calls++; return nil, errCallbackFailure }

type observedDecode struct {
	calls    int
	receiver *observedDecode
}

func (v *observedDecode) UnmarshalJSON([]byte) error {
	v.calls++
	v.receiver = v
	return errCallbackFailure
}

func TestCallbackIdentityAndInvocationCount(t *testing.T) {
	calls := 0
	_, err := jsoncodec.Marshal(failingText{&calls})
	if calls != 1 || !errors.Is(err, errCallbackFailure) {
		t.Fatalf("marshal calls=%d error=%v", calls, err)
	}
	stdCalls := 0
	_, want := json.Marshal(failingText{&stdCalls})
	if reflect.TypeOf(err) != reflect.TypeOf(want) || err.Error() != want.Error() {
		t.Fatalf("got %T %v; want %T %v", err, err, want, want)
	}
	var value observedDecode
	err = jsoncodec.Unmarshal([]byte(`{}`), &value)
	if err != errCallbackFailure || value.calls != 1 || value.receiver != &value {
		t.Fatalf("decode callback identity lost: calls=%d receiver=%p destination=%p error=%v", value.calls, value.receiver, &value, err)
	}
}

func TestNestedAndInterfaceErrorContracts(t *testing.T) {
	type inner struct{ N int }
	type outer struct{ A []inner }
	for _, input := range []string{`{"A":[{"N":"x"}]}`, `{"A":[{"N":1},{"N":false}]}`} {
		var got, want outer
		ge := jsoncodec.Unmarshal([]byte(input), &got)
		we := json.Unmarshal([]byte(input), &want)
		if !reflect.DeepEqual(ge, we) || !reflect.DeepEqual(got, want) {
			t.Fatalf("got %#v %#v; want %#v %#v", got, ge, want, we)
		}
	}
	var got, want any
	ge := jsoncodec.Unmarshal([]byte(`1e309`), &got)
	we := json.Unmarshal([]byte(`1e309`), &want)
	if !reflect.DeepEqual(ge, we) || !reflect.DeepEqual(got, want) {
		t.Fatalf("overflow: got %#v %#v; want %#v %#v", got, ge, want, we)
	}
	_, ge = jsoncodec.Marshal(map[bool]int{true: 1})
	_, we = json.Marshal(map[bool]int{true: 1})
	if !reflect.DeepEqual(ge, we) {
		t.Fatalf("unsupported map error: got %#v want %#v", ge, we)
	}
}

func TestDecodeReusedDestinationMatchesStdlib(t *testing.T) {
	type value struct {
		N      int
		Values map[string]int
	}
	got := value{N: 8, Values: map[string]int{"old": 4}}
	want := value{N: 8, Values: map[string]int{"old": 4}}
	input := []byte(`{"N":null,"Values":{"new":5}}`)
	ge := jsoncodec.Unmarshal(input, &got)
	we := json.Unmarshal(input, &want)
	if !reflect.DeepEqual(ge, we) || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v %v; want %#v %v", got, ge, want, we)
	}
}
