package authority

import (
	"errors"
	"fmt"
)

// wrapValidationError keeps class as the direct unwrap result and makes cause match via errors.Is.
func wrapValidationError(class error, field string, cause error) error {
	return &validationError{
		message: fmt.Sprintf("%v: %s: %v", class, field, cause),
		class:   class,
		cause:   cause,
	}
}

type validationError struct {
	message string
	class   error
	cause   error
}

func (e *validationError) Error() string { return e.message }
func (e *validationError) Unwrap() error { return e.class }

func (e *validationError) Is(target error) bool {
	return errors.Is(e.cause, target)
}
