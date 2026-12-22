package archtest

import (
	"bytes"
	"encoding/json"
	"testing"
)

// importBoundaryCase is one declarative import-boundary guard. The case name
// is the test it replaces, so failures still name the broken boundary.
type importBoundaryCase struct {
	name      string
	patterns  []string
	forbidden []forbiddenDep
}

var tokenAccountingForbiddenDeps = []forbiddenDep{
	{
		Substr: "github.com/pkoukk/tiktoken-go",
		ErrMsg: "guarded packages must not depend on tiktoken-go before adapter-scoped token accounting implementation",
	},
	{
		Substr: "github.com/tiktoken-go/tokenizer",
		ErrMsg: "guarded packages must not depend on tokenizer-family packages before adapter-scoped token accounting implementation",
	},
	{
		Substr: "github.com/daulet/tokenizers",
		ErrMsg: "guarded packages must not depend on Hugging Face tokenizers bindings before adapter-scoped token accounting implementation",
	},
	{
		Substr: "github.com/sugarme/tokenizer",
		ErrMsg: "guarded packages must not depend on tokenizer packages before adapter-scoped token accounting implementation",
	},
	{
		Substr: "github.com/huggingface/tokenizers",
		ErrMsg: "guarded packages must not depend on Hugging Face tokenizer packages before adapter-scoped token accounting implementation",
	},
	{
		Substr: "github.com/huggingface/tokenizers-go",
		ErrMsg: "guarded packages must not depend on Hugging Face tokenizer Go wrappers before adapter-scoped token accounting implementation",
	},
}

// transitiveImportBoundaries are checked against the full -deps closure:
// no package in the closure may have an import path containing a forbidden
// substring (assertDepsExcludeForbidden).
var transitiveImportBoundaries = []importBoundaryCase{
	{
		// Core model catalog logic stays free of models.dev adapters, plugin
		// packages, and vendor SDKs.
		name:     "TestCoreModelCatalogImportClosure",
		patterns: []string{"./internal/core/modelcatalog/..."},
		forbidden: []forbiddenDep{
			{
				Substr: "/internal/infra/modelcatalog",
				ErrMsg: "internal/core/modelcatalog must not import internal/infra/modelcatalog (use core ports; adapters live in infra)",
			},
			{
				Substr: "/internal/plugins/",
				ErrMsg: "internal/core/modelcatalog must not import protocol plugins",
			},
			{
				Substr: "github.com/openai/openai-go",
				ErrMsg: "internal/core/modelcatalog must not depend on OpenAI SDK",
			},
			{
				Substr: "github.com/anthropics/anthropic-sdk-go",
				ErrMsg: "internal/core/modelcatalog must not depend on Anthropic SDK",
			},
			{
				Substr: "google.golang.org/genai",
				ErrMsg: "internal/core/modelcatalog must not depend on Google GenAI SDK",
			},
		},
	},
	{
		// The models.dev adapter layer stays plugin- and SDK-free.
		name:     "TestInfraModelCatalogImportClosure",
		patterns: []string{"./internal/infra/modelcatalog/..."},
		forbidden: []forbiddenDep{
			{
				Substr: "/internal/plugins/",
				ErrMsg: "internal/infra/modelcatalog must not import protocol plugins",
			},
			{
				Substr: "github.com/openai/openai-go",
				ErrMsg: "internal/infra/modelcatalog must not depend on OpenAI SDK",
			},
		},
	},
	{
		// Canonical contracts never pull models.dev wire packages.
		name:     "TestPkgAipapiDoesNotImportModelCatalogInfra",
		patterns: []string{"./pkg/aipapi/..."},
		forbidden: []forbiddenDep{
			{
				Substr: "/internal/infra/modelcatalog",
				ErrMsg: "pkg/aipapi must not import model catalog infra (models.dev schema is non-contract)",
			},
		},
	},
	{
		name:     "TestCoreModelRegistryImportClosure",
		patterns: []string{"./internal/core/modelregistry/..."},
		forbidden: []forbiddenDep{
			{
				Substr: "/internal/infra/modelcatalog",
				ErrMsg: "internal/core/modelregistry must not import model catalog infrastructure",
			},
			{
				Substr: "/internal/plugins/",
				ErrMsg: "internal/core/modelregistry must not import protocol plugins",
			},
			{
				Substr: "github.com/openai/openai-go",
				ErrMsg: "internal/core/modelregistry must not depend on OpenAI SDK",
			},
			{
				Substr: "github.com/anthropics/anthropic-sdk-go",
				ErrMsg: "internal/core/modelregistry must not depend on Anthropic SDK",
			},
			{
				Substr: "google.golang.org/genai",
				ErrMsg: "internal/core/modelregistry must not depend on Google GenAI SDK",
			},
			{
				Substr: "github.com/aws/aws-sdk-go-v2",
				ErrMsg: "internal/core/modelregistry must not depend on AWS SDK",
			},
		},
	},
	{
		name:     "TestJSONCodecRemainsPublicLeaf",
		patterns: []string{"./pkg/jsoncodec"},
		forbidden: []forbiddenDep{
			{Substr: "github.com/aiproxer/aiproxer/internal/", ErrMsg: "public JSON codec must not import internal implementation packages"},
			{Substr: "github.com/aiproxer/aiproxer/pkg/aip", ErrMsg: "JSON codec must remain below canonical contracts, SDK, and composition"},
			{Substr: "github.com/aiproxer/aiproxer/connectors/", ErrMsg: "JSON codec must not depend on optional connectors"},
			{Substr: "github.com/aiproxer/aiproxer/connector-support/", ErrMsg: "JSON codec must not depend on optional connector support"},
			{Substr: "github.com/aiproxer/aiproxer/enterprise/", ErrMsg: "public JSON codec must not depend on Enterprise"},
		},
	},
	{
		// Composition roots and runtimebundle (standard wiring) never take a
		// non-test dependency on test-only reference packages.
		name: "TestProductionStandardWiringDoesNotDependOnReferenceSupport",
		patterns: []string{
			"./cmd/aipstd",
			"./internal/pluginreg/...",
			"./internal/infra/runtimebundle/...",
		},
		forbidden: []forbiddenDep{
			{Substr: "github.com/aiproxer/aiproxer/internal/refbackend", ErrMsg: "production wiring must not depend on internal/refbackend"},
			{Substr: "github.com/aiproxer/aiproxer/internal/refclient", ErrMsg: "production wiring must not depend on internal/refclient"},
		},
	},
	{
		// Tokenizer dependencies stay out of stable public contracts.
		name:      "TestPublicContractsDoNotDependOnTokenizerLibraries",
		patterns:  []string{"./pkg/aipapi/...", "./pkg/aipsdk/..."},
		forbidden: tokenAccountingForbiddenDeps,
	},
	{
		// Tokenizer dependencies stay out of core packages until later phases
		// add explicit adapter-scoped allowlists.
		name:      "TestInternalCoreDoesNotDependOnTokenizerLibraries",
		patterns:  []string{"./internal/core/..."},
		forbidden: tokenAccountingForbiddenDeps,
	},
	{
		// The path-virtualization feature stays tokenizer-free; token-margin
		// validation lives in the tiktoken corpus test instead.
		name:      "TestPathVirtualizationFeatureDoesNotDependOnTokenizerLibraries",
		patterns:  []string{"./internal/plugins/features/pathvirtualization/..."},
		forbidden: tokenAccountingForbiddenDeps,
	},
	{
		// Orchestration and core contracts stay free of official provider
		// client modules (openai-go, anthropic-sdk-go, genai, bedrockruntime).
		name:      "TestInternalCoreDoesNotDependOnVendorSDKs",
		patterns:  []string{"./internal/core/..."},
		forbidden: publicContractVendorSDKDeps,
	},
	{
		// The shared openai-go adapter layer stays provider-agnostic.
		name:     "TestOpenaiCompatSharedAdapterDoesNotImportConcreteProviders",
		patterns: []string{"./internal/plugins/backends/openaicompat/..."},
		forbidden: []forbiddenDep{
			{
				Substr: "/connectors/openrouter",
				ErrMsg: "internal/plugins/backends/openaicompat must not import external openrouter connector",
			},
			{
				Substr: "/connectors/nvidia",
				ErrMsg: "internal/plugins/backends/openaicompat must not import external nvidia connector",
			},
		},
	},
	{
		// Public auth DTOs do not pull core, plugins, or provider SDKs into
		// the stable auth package (transitively).
		name:     "TestPkgAipsdkAuthImportClosure_staysSDKLocal",
		patterns: []string{"./pkg/aipsdk/auth"},
		forbidden: []forbiddenDep{
			{Substr: "/internal/core/", ErrMsg: "pkg/aipsdk/auth must not depend on internal/core (transitively)"},
			{Substr: "/internal/plugins/", ErrMsg: "pkg/aipsdk/auth must not depend on internal/plugins (transitively)"},
			{Substr: "github.com/openai/openai-go", ErrMsg: "pkg/aipsdk/auth must not depend on OpenAI Go SDK (transitively)"},
			{Substr: "github.com/anthropics/anthropic-sdk-go", ErrMsg: "pkg/aipsdk/auth must not depend on Anthropic SDK (transitively)"},
			{Substr: "github.com/aws/aws-sdk-go-v2", ErrMsg: "pkg/aipsdk/auth must not depend on AWS SDKs (transitively)"},
		},
	},
}

func TestImportBoundaries_TransitiveDepsExcludeForbidden(t *testing.T) {
	t.Parallel()
	for _, tc := range transitiveImportBoundaries {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertDepsExcludeForbidden(t, tc.patterns, tc.forbidden)
		})
	}
}

// directImportBoundaries are checked against direct imports only: no matched
// package may directly import a forbidden substring
// (assertDirectImportsExcludeRules).
var directImportBoundaries = []importBoundaryCase{
	{
		// Auth ports stay free of official protocol plugins, the HTTP server
		// stack, and transport-layer SDKs.
		name:     "TestInternalCoreAuthDoesNotImportConcretePluginsOrStdhttp",
		patterns: []string{"./internal/core/auth"},
		forbidden: []forbiddenDep{
			{Substr: "/internal/plugins/", ErrMsg: "internal/core/auth must not import concrete protocol plugins"},
			{Substr: "/internal/stdhttp", ErrMsg: "internal/core/auth must not import stdhttp; auth ports stay transport-agnostic"},
			{Substr: "/pkg/aipsdk/transport/", ErrMsg: "internal/core/auth must not import pkg/aipsdk/transport (driving-adapter only)"},
			{Substr: "github.com/openai/openai-go", ErrMsg: "internal/core/auth must not import OpenAI provider SDK"},
			{Substr: "github.com/anthropics/anthropic-sdk-go", ErrMsg: "internal/core/auth must not import Anthropic SDK"},
			{Substr: "github.com/aws/aws-sdk-go-v2", ErrMsg: "internal/core/auth must not import AWS SDKs"},
			{Substr: "log/slog", ErrMsg: "internal/core/auth must not import log/slog; use EventSink wiring from infra"},
		},
	},
	{
		name:     "TestInternalCoreRuntimeDoesNotImportProviderSDKsOrProtocolPlugins",
		patterns: []string{"./internal/core/runtime/..."},
		forbidden: []forbiddenDep{
			{Substr: "/internal/plugins/", ErrMsg: "internal/core/runtime must not import concrete protocol plugins"},
			{Substr: "github.com/openai/openai-go", ErrMsg: "internal/core/runtime must not import OpenAI provider SDK"},
			{Substr: "github.com/anthropics/anthropic-sdk-go", ErrMsg: "internal/core/runtime must not import Anthropic SDK"},
			{Substr: "google.golang.org/genai", ErrMsg: "internal/core/runtime must not import Google GenAI SDK"},
			{Substr: "github.com/aws/aws-sdk-go-v2/service/bedrockruntime", ErrMsg: "internal/core/runtime must not import Bedrock runtime SDK"},
		},
	},
	{
		// Transport/diagnostic helpers inside the core zone stay thin: they
		// only translate transport/diagnostic concerns inward.
		name: "TestCoreTransportHelpersStayThin",
		patterns: []string{
			"./internal/core/http/...",
			"./internal/core/admin/...",
			"./internal/core/diag/...",
			"./internal/core/securesession/adapters/diag/...",
		},
		forbidden: []forbiddenDep{
			{Substr: "/internal/plugins/backends", ErrMsg: "core transport helpers must not directly import backend plugins"},
			{Substr: "github.com/openai/openai-go", ErrMsg: "core transport helpers must not directly import OpenAI provider SDK"},
			{Substr: "github.com/anthropics/anthropic-sdk-go", ErrMsg: "core transport helpers must not directly import Anthropic SDK"},
			{Substr: "google.golang.org/genai", ErrMsg: "core transport helpers must not directly import Google GenAI SDK"},
			{Substr: "github.com/aws/aws-sdk-go-v2", ErrMsg: "core transport helpers must not directly import AWS SDK"},
			{Substr: "/internal/infra/", ErrMsg: "core transport helpers must not directly import internal/infra"},
			{Substr: "/internal/standardplugins", ErrMsg: "core transport helpers must not directly import composition root standardplugins"},
			{Substr: "/internal/pluginreg", ErrMsg: "core transport helpers must not directly import composition root pluginreg"},
			{Substr: "/internal/stdhttp", ErrMsg: "core transport helpers must not directly import composition root stdhttp"},
			{Substr: "/internal/infra/runtimebundle", ErrMsg: "core transport helpers must not directly import composition root runtimebundle"},
		},
	},
	{
		// Canonical LLM contracts stay free of transport auth DTOs.
		name:     "TestPkgAipapiDoesNotImportAuthSDKPackages",
		patterns: []string{"./pkg/aipapi"},
		forbidden: []forbiddenDep{
			{Substr: "github.com/aiproxer/aiproxer/pkg/aipsdk/auth", ErrMsg: "pkg/aipapi must not import pkg/aipsdk/auth"},
			{Substr: "github.com/aiproxer/aiproxer/internal/core/auth", ErrMsg: "pkg/aipapi must not import internal/core/auth"},
		},
	},
	{
		// Frontend production code must not import internal/plugins/backends.
		name:     "TestFrontendsDoNotImportBackends",
		patterns: []string{"./internal/plugins/frontends/..."},
		forbidden: []forbiddenDep{
			{
				Substr: "github.com/aiproxer/aiproxer/internal/plugins/backends",
				ErrMsg: "internal/plugins/frontends must not import internal/plugins/backends",
			},
		},
	},
	{
		// Core must not import the OpenResponses protocol wire codec.
		name:     "TestOpenResponsesProtocolBoundaryRules_core",
		patterns: []string{"./internal/core/..."},
		forbidden: []forbiddenDep{
			{
				Substr: "github.com/aiproxer/aiproxer/internal/plugins/protocols/openresponses",
				ErrMsg: "core must not import protocol wire codecs",
			},
		},
	},
	{
		// The OpenResponses wire codec must not import reference
		// clients/backends or provider SDKs.
		name:     "TestOpenResponsesProtocolBoundaryRules_openresponses",
		patterns: []string{"./internal/plugins/protocols/openresponses/..."},
		forbidden: []forbiddenDep{
			{
				Substr: "github.com/aiproxer/aiproxer/internal/refclient",
				ErrMsg: "openresponses must not import refclient",
			},
			{
				Substr: "github.com/aiproxer/aiproxer/internal/refbackend",
				ErrMsg: "openresponses must not import refbackend",
			},
			{
				Substr: "github.com/openai/openai-go",
				ErrMsg: "openresponses must not import openai-go SDK",
			},
			{
				Substr: "github.com/anthropics/anthropic-sdk-go",
				ErrMsg: "openresponses must not import anthropic-sdk-go",
			},
			{
				Substr: "github.com/google/generative-ai-go",
				ErrMsg: "openresponses must not import generative-ai-go",
			},
			{
				Substr: "github.com/aws/aws-sdk-go-v2",
				ErrMsg: "openresponses must not import aws-sdk-go-v2",
			},
		},
	},
}

func TestImportBoundaries_DirectImportsExcludeForbidden(t *testing.T) {
	t.Parallel()
	for _, tc := range directImportBoundaries {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertDirectImportsExcludeRules(t, tc.patterns, tc.forbidden)
		})
	}
}

const (
	meteringPath  = "github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	economicsPath = "github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	authorityPath = "github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
)

// TestDualPlaneEconomicsPublicPackageDAG locks the Phase 3 import DAG:
// authority → economics → metering (no cycles; metering stays leaf).
func TestDualPlaneEconomicsPublicPackageDAG(t *testing.T) {
	t.Parallel()

	meteringImports := directPackageImports(t, "./pkg/aipsdk/metering")
	economicsImports := directPackageImports(t, "./pkg/aipsdk/economics")
	authorityImports := directPackageImports(t, "./pkg/aipsdk/authority")

	assertImportAbsent(t, "metering", meteringImports, economicsPath)
	assertImportAbsent(t, "metering", meteringImports, authorityPath)

	assertImportPresent(t, "economics", economicsImports, meteringPath)
	assertImportAbsent(t, "economics", economicsImports, authorityPath)

	assertImportPresent(t, "authority", authorityImports, economicsPath)
	assertImportPresent(t, "authority", authorityImports, meteringPath)
}

func directPackageImports(t *testing.T, pattern string) map[string]struct{} {
	t.Helper()
	out, err := cachedGoList(t, "-json", "-test=false", pattern)
	if err != nil {
		t.Fatalf("go list %s: %v", pattern, err)
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	if !dec.More() {
		t.Fatalf("go list %s: empty output", pattern)
	}
	var pkg goListPackage
	if err := dec.Decode(&pkg); err != nil {
		t.Fatalf("decode %s: %v", pattern, err)
	}
	set := make(map[string]struct{}, len(pkg.Imports))
	for _, imp := range pkg.Imports {
		set[imp] = struct{}{}
	}
	return set
}

func assertImportPresent(t *testing.T, pkg string, imports map[string]struct{}, want string) {
	t.Helper()
	if _, ok := imports[want]; !ok {
		t.Fatalf("%s must import %s (dual-plane economics DAG)", pkg, want)
	}
}

func assertImportAbsent(t *testing.T, pkg string, imports map[string]struct{}, forbid string) {
	t.Helper()
	if _, ok := imports[forbid]; ok {
		t.Fatalf("%s must not import %s (dual-plane economics DAG)", pkg, forbid)
	}
}
