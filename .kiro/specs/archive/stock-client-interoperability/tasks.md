# Work orders

- [x] 1. Implement custom Responses tools and prove native and Chat round trips (#2217)
  - _Requirements:_ 2
  - _Boundary:_ canonical tools, relevant adapters and candidate policy.
- [x] 2. Resolve bare models and prove retained/canonical parity (#2214)
  - _Requirements:_ 1
  - _Depends:_ 1
  - _Boundary:_ registry, routing, standard request ingress and observability.
- [x] 3. Advertise routable IDs and retain the pinned-only operator option (#2222)
  - _Requirements:_ 1
  - _Depends:_ 2
  - _Boundary:_ models listing and its registry publication.
- [x] 4. Preserve Anthropic generation fields and map supported equivalents (#2215)
  - _Requirements:_ 3
  - _Boundary:_ canonical generation controls and provider adapters.
- [x] 5. Preserve the remaining Chat request fields (#2216)
  - _Requirements:_ 3
  - _Depends:_ 4
  - _Boundary:_ Chat adapters, existing control carriage and admission.
- [x] 6. Keep stock-client affinity and grouping scoped to the principal (#2223)
  - _Requirements:_ 4
  - _Boundary:_ frontend hint extraction and executor affinity, with no new authority.
- [x] 7. Bind opaque Responses IDs to the active turn and prove cancellation isolation (#2225)
  - _Requirements:_ 5
  - _Boundary:_ interactive Responses lifecycle and existing cancellation authority.
- [x] 8. Preserve assistant refusal history with precise client errors (#2221)
  - _Requirements:_ 5
  - _Boundary:_ media decoding, target admission and serialization.
- [x] 9. Complete the release SDK gate with bare model selection and Responses custom replay (#2219)
  - _Requirements:_ 1, 2, 3
  - _Depends:_ 1, 2, 4, 5
  - _Boundary:_ extend the existing spawned-proxy fixtures in Python and TypeScript, preserving the matrix's exact upstream capture and typed-error assertions.

## Completion Status

- [x] Requirements 1–5 and all nine work orders validated on merged main `39b3c8467a21b3fa713b7d175bf9bb89bccf2353`.
- [x] The spawned stock SDK gate passed all 156 cases with official Python and TypeScript clients.
- [x] Architecture, mounted protocol, routing, model discovery, and cancellation checks passed.
