//go:build !jsoncodec_stdlib

package jsoncodec

import (
	stdjson "encoding/json"
	"reflect"
	"testing"
)

// acceptanceProbeDoc is an ordinary eligible destination: a struct with no
// custom callbacks that also carries unknown fields for the decoder to skip.
type acceptanceProbeItem struct {
	Text string `json:"text"`
}

type acceptanceProbeDoc struct {
	Known []acceptanceProbeItem `json:"known"`
}

// FuzzGoccyAcceptanceIsSubsetOfStdlib pins the invariant that lets Unmarshal
// decode in a single pass: the compatible decoder must never accept bytes
// stdlib rejects. If this fires, the redundant pre-scan has to come back.
func FuzzGoccyAcceptanceIsSubsetOfStdlib(f *testing.F) {
	for _, seed := range []string{
		`{"known":[{"text":"ok"}]}`,
		`{"known":[],"unknown":"\ud800"}`,
		`{"known":[],"unknown":{"bad":"\x"}}`,
		`{"known":[]} trailing`,
		`{"known":[]}{"known":[]}`,
		`{"known":[],"unknown":nul}`,
		"{\"known\":[],\"unknown\":\"a\tb\"}",
		"{\"known\":[],\"unknown\":\"\xff\"}",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var doc acceptanceProbeDoc
		err := decodeIsolated(data, reflect.ValueOf(&doc).Elem(), &doc)
		if err == nil && !stdjson.Valid(data) {
			t.Fatalf("compatible decoder accepted invalid JSON: %q", data)
		}
	})
}
