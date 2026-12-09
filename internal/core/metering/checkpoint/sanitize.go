package checkpoint

import "github.com/aiproxer/aiproxer/pkg/aipapi"

// SanitizeCall clears the resume token from the value passed to token counting.
func SanitizeCall(c aipapi.Call) aipapi.Call {
	c.Session.ResumeToken = ""
	return c
}
