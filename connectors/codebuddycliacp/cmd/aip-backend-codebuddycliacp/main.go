package main

import (
	"github.com/aiproxer/aiproxer/connectors/codebuddycliacp/internal/service"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func main() {
	backendplugin.Main("aip-backend-codebuddycliacp", service.New())
}
