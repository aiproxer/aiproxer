// Command testcmd serves the openai-chatgpt-plan backend plugin with its
// Responses transport addressed to a LOCAL REFERENCE SERVER.
//
// It is the connector's TEST-ONLY executable. It is NOT the shipped command
// (cmd/aip-backend-openaichatgptplan), it is not named by the release metadata,
// and it cannot be selected by configuration: the shipped configuration surface
// has no endpoint key at all (ParseConfigYAML refuses responses_base_url), so
// production execution always sends to the documented public resource.
//
// The reference base URL is linked into this binary at build time
// (-ldflags -X main.referenceBaseURL=...) by the host test staging helper,
// which validates that it is a loopback endpoint before building. Baking the
// endpoint into the executable means it travels with the binary alone when
// the trust layer stages a digest-named copy elsewhere: no file beside the
// executable is read, and nothing is written into a staging directory after
// verification. A build without the -X value fails closed below instead of
// silently calling the public provider, which is exactly what a staged test
// must never do. The ABI serving, the descriptor and the connector service
// are the production ones; only the endpoint the staged host integration is
// built to observe differs.
package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/aiproxer/aiproxer/connectors/openaichatgptplan/internal/service"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

// referenceBaseURL is the loopback reference endpoint linked into this
// test-only binary by the fixture staging helper (-X main.referenceBaseURL).
// It is empty in every other build, including the shipped command, which
// never links this package.
var referenceBaseURL string

func main() {
	if strings.TrimSpace(referenceBaseURL) == "" {
		fmt.Fprint(os.Stderr, "openai-chatgpt-plan test connector: built without a reference endpoint (link with -ldflags -X main.referenceBaseURL=<loopback URL>)\n")
		os.Exit(1)
	}
	connector, err := service.NewWithReferenceEndpoint(referenceBaseURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "openai-chatgpt-plan test connector: %v\n", err)
		os.Exit(1)
	}
	backendplugin.Main("aip-backend-openaichatgptplan", connector)
}
