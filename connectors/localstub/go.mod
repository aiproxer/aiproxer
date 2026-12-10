module github.com/aiproxer/aiproxer/connectors/localstub

go 1.26.6

toolchain go1.26.11

require (
	github.com/aiproxer/aiproxer v0.0.0
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/Microsoft/go-winio v0.6.4 // indirect
	github.com/goccy/go-json v0.12.0 // indirect
	golang.org/x/net v0.63.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261202194610-22e8acf14972 // indirect
	google.golang.org/grpc v1.85.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

// Local development: replace points at the monorepo root so GOWORK=off module
// tests/builds resolve public pkg/api contracts. Published releases omit this
// replace and depend on a tagged github.com/aiproxer/aiproxer version
// (see release.yaml).
replace github.com/aiproxer/aiproxer => ../..
