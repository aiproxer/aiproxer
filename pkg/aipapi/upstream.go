package aipapi

import (
	"errors"
	"fmt"
)

// ErrRecoverablePreOutput is a stable sentinel for upstream failures that the core
// may swallow and retry on another route candidate before client-visible output begins.
var ErrRecoverablePreOutput = errors.New("aipapi: recoverable pre-output upstream failure")

// OutputPhase classifies whether visible output had started when the failure occurred.
type OutputPhase string

const (
	PhasePreOutput  OutputPhase = "pre_output"
	PhasePostOutput OutputPhase = "post_output"
)

// UpstreamFailureError is a structured upstream error for orchestration (executor, diagnostics).
type UpstreamFailureError struct {
	Phase        OutputPhase
	Recoverable  bool
	Reason       string
	CandidateKey string
}

func (e *UpstreamFailureError) Error() string {
	if e.Reason != "" {
		return e.Reason
	}
	if e.Recoverable && e.Phase == PhasePreOutput {
		return "upstream failure (recoverable, pre-output)"
	}
	return "upstream failure"
}

// Unwrap returns ErrRecoverablePreOutput when a pre-output failure is recoverable.
func (e *UpstreamFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Recoverable && e.Phase == PhasePreOutput {
		return ErrRecoverablePreOutput
	}
	return nil
}

// ProviderAnswerError is implemented by adapter errors that prove the provider
// received the request and answered with an HTTP error response. It is a
// neutral fact for orchestration and billing: the status class, never the
// provider's response body or credentials.
//
// A transport failure, a timeout, a missing response or a caller cancellation
// is not a provider answer and must not implement this contract.
type ProviderAnswerError interface {
	error
	// ProviderAnswerStatusCode reports the HTTP status the provider returned.
	// Implementations must report an error status (>= 400).
	ProviderAnswerStatusCode() int
}

// ProviderAnswerStatus returns the provider's HTTP error status carried by err
// (including a wrapped [ProviderAnswerError]) and whether err is a provider
// answer at all.
func ProviderAnswerStatus(err error) (int, bool) {
	var answer ProviderAnswerError
	if err == nil || !errors.As(err, &answer) || answer == nil {
		return 0, false
	}
	status := answer.ProviderAnswerStatusCode()
	if status < 400 || status > 599 {
		return 0, false
	}
	return status, true
}

// WithProviderAnswerStatus wraps err so the provider's HTTP error status rides
// the error chain as a [ProviderAnswerError]. It rejects status codes that
// cannot be a provider error answer, returning err unchanged.
func WithProviderAnswerStatus(err error, status int) error {
	if err == nil || status < 400 || status > 599 {
		return err
	}
	return &providerAnswerStatusError{cause: err, status: status}
}

type providerAnswerStatusError struct {
	cause  error
	status int
}

func (e *providerAnswerStatusError) Error() string { return e.cause.Error() }

func (e *providerAnswerStatusError) Unwrap() error { return e.cause }

func (e *providerAnswerStatusError) ProviderAnswerStatusCode() int { return e.status }

type recoverablePreOutputError struct {
	cause error
}

func (e *recoverablePreOutputError) Error() string {
	return fmt.Sprintf("%v: %v", ErrRecoverablePreOutput, e.cause)
}

func (e *recoverablePreOutputError) Unwrap() []error {
	return []error{ErrRecoverablePreOutput, e.cause}
}

func RecoverablePreOutputError(err error) error {
	if err == nil {
		return nil
	}
	return &recoverablePreOutputError{cause: err}
}

// IsRecoverablePreOutput reports whether err should allow another backend attempt
// before client-visible output has been committed for the active attempt.
func IsRecoverablePreOutput(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrRecoverablePreOutput) {
		return true
	}
	var uf *UpstreamFailureError
	return errors.As(err, &uf) && uf.Recoverable && uf.Phase == PhasePreOutput
}
