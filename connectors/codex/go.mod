module github.com/aiproxer/aiproxer/connectors/codex

go 1.26.6

toolchain go1.26.11

require (
	github.com/aiproxer/aiproxer v0.1.0
	github.com/aiproxer/aiproxer/connector-support/acp v0.0.0
	github.com/aiproxer/aiproxer/connector-support/openaicompat v0.0.0-00010101000000-000000000000
	github.com/gorilla/websocket v1.5.4-0.20240701034025-d67f41855da4
	github.com/tiktoken-go/tokenizer v0.10.0
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/Microsoft/go-winio v0.6.4 // indirect
	github.com/dlclark/regexp2/v2 v2.5.1 // indirect
	github.com/goccy/go-json v0.12.0 // indirect
	github.com/kr/pretty v0.3.1 // indirect
	github.com/rogpeppe/go-internal v1.14.1 // indirect
	golang.org/x/net v0.63.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261202194610-22e8acf14972 // indirect
	google.golang.org/grpc v1.85.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
	gopkg.in/check.v1 v1.0.0-20201130134442-10cb98267c6c // indirect
)

replace github.com/aiproxer/aiproxer => ../..

replace github.com/aiproxer/aiproxer/connector-support/acp => ../../connector-support/acp

replace github.com/aiproxer/aiproxer/connector-support/openaicompat => ../../connector-support/openaicompat
