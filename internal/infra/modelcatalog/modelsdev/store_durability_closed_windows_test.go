//go:build windows

package modelsdev

import (
	"errors"

	"golang.org/x/sys/windows"
)

// isClosedHandleError reports whether err is the Windows closed-handle
// failure: File.Stat goes straight to the handle, so a released file
// surfaces ERROR_INVALID_HANDLE rather than fs.ErrClosed.
func isClosedHandleError(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_HANDLE)
}
