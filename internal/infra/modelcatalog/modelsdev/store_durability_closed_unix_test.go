//go:build !windows

package modelsdev

import (
	"errors"
	"os"
)

// isClosedHandleError reports whether err is the Unix closed-file failure.
func isClosedHandleError(err error) bool {
	return errors.Is(err, os.ErrClosed)
}
