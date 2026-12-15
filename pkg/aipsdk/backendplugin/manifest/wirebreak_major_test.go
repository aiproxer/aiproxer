// Major-1 manifests are rejected; only protocol major 2 is supported
// (2601-10 wire break).

package manifest_test

import (
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin/manifest"
)

func manifestWithMajor(major uint32) manifest.Manifest {
	return manifest.Manifest{
		Schema: manifest.SchemaV1, PluginID: "io.x.y", Version: "1", BuildID: "b",
		Executable: "bin/x", SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ProtocolMajor: major, Platforms: []manifest.Platform{{OS: "linux", Arch: "amd64"}},
		Exports: []manifest.Export{{
			Kind: "k", CredentialMode: backendplugin.CredentialModeNone,
			AccessScope: backendplugin.AccessScopeLocalOnly, ProcessSharing: backendplugin.ProcessSharingPerInstance,
			ExecutionClass: aipsdk.BackendExecutionInference,
		}},
	}
}

func TestWireBreak_Major1ManifestRejected(t *testing.T) {
	t.Parallel()
	if err := manifestWithMajor(backendplugin.ProtocolMajorV2).Validate(); err != nil {
		t.Fatalf("fixture sanity: major-2 manifest must validate at HEAD and post-break: %v", err)
	}
	if err := manifestWithMajor(1).Validate(); !errors.Is(err, manifest.ErrInvalidManifest) {
		t.Fatalf("major-1 manifest accepted at HEAD, err=%v, want ErrInvalidManifest", err)
	}
}
