package diagredact

// WithSafeMessage replaces an error's diagnostic text with a trusted message
// while preserving the cause for typed classification.
func WithSafeMessage(err error, message string) error {
	if err == nil {
		return nil
	}
	return &safeError{cause: err, message: message}
}

type safeError struct {
	cause   error
	message string
}

func (e *safeError) Error() string    { return e.message }
func (e *safeError) GoString() string { return e.message }
func (e *safeError) Unwrap() error    { return e.cause }
