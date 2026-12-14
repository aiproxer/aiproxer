package aipapi_test

import (
	"context"
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func ExampleTextPart() {
	p := aipapi.TextPart("hello")
	fmt.Println(string(p.Kind), p.Text)
	// Output: text hello
}

func ExampleNewFixedEventStream() {
	ctx := context.Background()
	st := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "hi"},
		{Kind: aipapi.EventResponseFinished},
	})
	out, err := aipapi.Collect(ctx, st)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(out.Text.String())
	// Output: hi
}

func ExampleCall_Validate() {
	c := aipapi.Call{
		ID: "call-1",
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ping"}},
		}},
	}
	if err := c.Validate(); err != nil {
		fmt.Println("invalid:", err)
		return
	}
	fmt.Println("valid")
	// Output: valid
}

func ExampleNewBackendCaps() {
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools)
	_, hasStream := caps[aipapi.CapabilityStreaming]
	_, hasVision := caps[aipapi.CapabilityVision]
	fmt.Println(hasStream, hasVision)
	// Output: true false
}

func ExampleNegotiate() {
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools)
	lossless := aipapi.Negotiate([]aipapi.Capability{aipapi.CapabilityStreaming, aipapi.CapabilityTools}, caps)
	fmt.Println(lossless.Kind, lossless.Err())
	reject := aipapi.Negotiate([]aipapi.Capability{aipapi.CapabilityVision}, caps)
	fmt.Println(reject.Kind, reject.Missing)
	downgrade := aipapi.Negotiate([]aipapi.Capability{aipapi.CapabilityReasoning}, caps)
	fmt.Println(downgrade.Kind, downgrade.Downgraded)
	// Output:
	// lossless <nil>
	// reject [vision]
	// downgrade [reasoning]
}

func ExampleCollect() {
	ctx := context.Background()
	st := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "hello "},
		{Kind: aipapi.EventTextDelta, Delta: "world"},
		{Kind: aipapi.EventUsageDelta, InputTokens: 10, OutputTokens: 5},
		{Kind: aipapi.EventResponseFinished, FinishReason: "stop"},
	})
	out, err := aipapi.Collect(ctx, st)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(out.Text.String(), out.FinishReceived, out.FinishReason, out.InputTokens, out.OutputTokens)
	// Output: hello world true stop 10 5
}
