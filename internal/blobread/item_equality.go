package blobread

import (
	"reflect"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// EqualItems compares an isolated item snapshot with a current trajectory.
// Blob handles are immutable; distinct handles must never compare equal by
// inspecting the source's private state or digest metadata.
func EqualItems(snapshot, current []aipapi.Item) bool {
	if len(snapshot) != len(current) {
		return false
	}
	for i, a := range snapshot {
		b := current[i]
		if !equalPartBlobs(a.Content, b.Content) {
			return false
		}
		if (a.ToolResult == nil) != (b.ToolResult == nil) {
			return false
		}
		if a.ToolResult != nil && (a.ToolResult.OutputBlob != b.ToolResult.OutputBlob ||
			a.ToolResult.CustomOutputBlob != b.ToolResult.CustomOutputBlob ||
			!equalPartBlobs(a.ToolResult.Parts, b.ToolResult.Parts)) {
			return false
		}
		if !reflect.DeepEqual(a, b) {
			return false
		}
	}
	return true
}

func equalPartBlobs(a, b []aipapi.ContentPart) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].TextBlob != b[i].TextBlob || a[i].RefusalBlob != b[i].RefusalBlob || a[i].FileDataBlob != b[i].FileDataBlob {
			return false
		}
	}
	return true
}
