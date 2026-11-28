// Package provideranswer attaches the neutral "the provider answered with an
// HTTP error status" fact to backend Open/Recv errors.
//
// The fact is deliberately narrow: it proves only that the provider received
// the request and returned an HTTP error response. Core consumes it through
// aipapi.ProviderAnswerStatus and never inspects the SDK error shape, the
// provider's body text or any credential. Transport failures, timeouts,
// caller cancellations and missing responses never acquire the fact, and an
// adapter must not attach it after output has been produced.
package provideranswer

import (
	"errors"

	"github.com/aiproxer/aiproxer/internal/infra/diagredact"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"
)

// FromOpenAISDK wraps err with the neutral provider-answer status when err (or
// its chain) is the OpenAI SDK's HTTP response error. SDK stream errors get a
// safe summary instead, without implying an HTTP response status.
func FromOpenAISDK(err error) error {
	var apiErr *openai.Error
	if errors.As(err, &apiErr) && apiErr != nil {
		return aipapi.WithProviderAnswerStatus(err, apiErr.StatusCode)
	}
	if _, ok := errors.AsType[*ssestream.StreamError](err); ok {
		return diagredact.WithSafeMessage(err, "OpenAI-compatible upstream stream failed")
	}
	return err
}
