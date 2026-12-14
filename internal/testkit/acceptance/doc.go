// Package acceptance is tier 1 of the two-tier product-behavior layer: a
// small, curated set of in-process real-stack journey tests that run in the
// default `make test` lane.
//
// Tier 1 (this package) builds the real stock host in process
// (runtimebundle.BuildHost plus the standard HTTP composition), points it at
// loopback httptest upstreams, and drives client requests through the real
// frontend -> core -> backend stack. Tests are hermetic: no compiled binary,
// no external network, no credentials beyond test-only env roots. Each
// journey asserts both the request the upstream recorded and the
// client-visible outcome. Micro-regression tests stay with their owning
// packages; adding one here requires a composition, routing, failover,
// reload, or protocol-pair claim that no cheaper layer observes, plus a
// Required entry in required.go.
//
// Tier 2 is black-box binary acceptance: the compiled aipstd driven through
// real HTTP and stock SDK clients over loopback fake providers. Its
// required-journey registry lives in internal/testkit/productsmoke
// (`make verify-product`, build tag `productsmoke`), and the stock Python
// and TypeScript SDK matrix runs under `make test-stock-sdk-matrix`. Tier 2
// proves the shipped artifact, not just the in-process composition; a tier 2
// failure is a product-behavior failure, never a skippable environment
// flake.
//
// Test functions in this package follow the behavior-oriented naming rule
// TestAcceptance_<Workflow>_<Scenario>_<ExpectedOutcome> so a failure names
// the broken product behavior. The tier census in tiers_test.go keeps the
// Required registry, the test functions, the tier 2 targets, and the
// canonical benchmark set (Makefile BENCH_PACKAGES) from drifting apart.
package acceptance
