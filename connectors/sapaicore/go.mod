module github.com/aiproxer/aiproxer/connectors/sapaicore

go 1.26.6

toolchain go1.26.12

replace github.com/aiproxer/aiproxer => ../..

replace github.com/aiproxer/aiproxer/connector-support/boundedbody => ../../connector-support/boundedbody

replace github.com/aiproxer/aiproxer/connector-support/openaicompat => ../../connector-support/openaicompat

replace github.com/aiproxer/aiproxer/connector-support/oauthcred => ../../connector-support/oauthcred

require (
	github.com/aiproxer/aiproxer v0.0.0
	github.com/aiproxer/aiproxer/connector-support/boundedbody v0.0.0-00010101000000-000000000000
	github.com/aiproxer/aiproxer/connector-support/oauthcred v0.0.0-00010101000000-000000000000
	github.com/aiproxer/aiproxer/connector-support/openaicompat v0.0.0-00010101000000-000000000000
	google.golang.org/grpc v1.86.0
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/Microsoft/go-winio v0.6.4 // indirect
	github.com/goccy/go-json v0.12.0 // indirect
	golang.org/x/net v0.65.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261202194610-22e8acf14972 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)
