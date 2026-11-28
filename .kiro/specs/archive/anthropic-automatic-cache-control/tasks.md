# Implementation Plan

- [x] 1. Carry and negotiate client automatic caching without weakening unrelated frozen requirements
  - Keep original intent across both admission points and failover; report only the candidate-local downgrade.
  - _Requirements: 1, 2_
  - _Boundary: public canonical contract and core candidate admission_
  - _Validation: canonical and runtime admission package tests_
- [x] 2. Decode automatic controls and explicitly handle unrepresented breakpoint positions
  - Exercise canonical and hybrid external handlers and leave native forwarding unchanged.
  - _Requirements: 1, 2_
  - _Boundary: Anthropic frontend plugin_
  - _Depends: 1 carrier and context contracts_
  - _Validation: Anthropic frontend package tests_
- [x] 3. Resolve and serialize provider cache control once, including eligible renewal
  - Observe the actual foreground lifetime; no change to keep-warm activation.
  - _Requirements: 1, 2, 3_
  - _Boundary: Anthropic backend and Messages protocol adapter_
  - _Depends: 1 carrier and capability contracts_
  - _Validation: Anthropic backend and Messages protocol package tests_
- [x] 4. Wire verified precedence, failover and diagnostics into the stock route
  - Assert actual provider JSON and document the shipped policy and deferred destinations.
  - _Requirements: 1, 2, 3_
  - _Boundary: stock mock-wire integration and operator documentation_
  - _Depends: 1, 2, 3_
  - _Validation: standard plugins mock-wire regression tests_

## Feature completion gate

- [x] Verify the delivered revision on main and archive the spec. See [validation evidence](validation.md).
