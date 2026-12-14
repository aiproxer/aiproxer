package aipapi_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func fileRefCall(part aipapi.ContentPart) aipapi.Call {
	return aipapi.Call{Items: []aipapi.Item{{
		Kind:    aipapi.ItemKindMessage,
		Role:    aipapi.RoleUser,
		Content: []aipapi.ContentPart{part},
	}}}
}

func TestPartFileRef_requiresFileRefThroughCall(t *testing.T) {
	t.Parallel()

	call := fileRefCall(aipapi.ContentPart{Kind: aipapi.ContentPartFileRef})
	if err := call.Validate(); err == nil {
		t.Fatal("expected error for empty FileRef")
	}
}

func TestPartFileRef_validThroughCall(t *testing.T) {
	t.Parallel()

	call := fileRefCall(aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: "file-abc123", FileMIME: "application/pdf", FileName: "report.pdf"})
	if err := call.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestPartFileRef_emptyFileRefRejected(t *testing.T) {
	t.Parallel()

	call := fileRefCall(aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileMIME: "application/pdf"})
	if err := call.Validate(); err == nil {
		t.Fatal("expected error for empty FileRef")
	}
}

func TestPartFileRef_mimeAndNameOptional(t *testing.T) {
	t.Parallel()

	call := fileRefCall(aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: "file-xyz"})
	if err := call.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
