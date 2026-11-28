# Stock-client interoperability requirements

Client applications choose a real model and send ordinary protocol requests to AIProxer. These slices cover the routing, canonical contracts, and lifecycle changes in #2226 that cross adapter boundaries.

## Requirement 1 — Bare model resolution and discovery (#2214, #2222)

1. When a client supplies a bare model and no higher-priority route is active, AIProxer shall select a unique exact canonical model match, then a unique exact native match when no canonical match exists, then the first matching operator alias when the registry has no match.
2. If a model is unknown or ambiguous, AIProxer shall use the operator's default route by default and report the requested and effective model and reason in a structured log, with a counter by reason.
3. Where the operator selects reject, an unknown or ambiguous bare model shall yield the frontend's model-not-found error before an upstream request.
4. When requesting the OpenAI models list, clients shall see the existing pinned IDs and each bare ID that resolves to the corresponding backend. Where pinned-only listing is configured, clients shall see the existing pinned list.
5. The retained and canonical request lanes shall agree on route and effective model. Existing explicit routes and administrative overrides shall retain their documented precedence.

## Requirement 2 — Responses custom tools (#2217)

1. When a Responses client supplies a custom tool declaration or replays its call and output, AIProxer shall preserve its name, input string, format and call identity on a native Responses backend.
2. When routing to a Chat backend, the interoperable policy shall log the projection to a function with one string input, then reconstruct the Responses custom call and its output items on replay. Where strict policy is selected, the attempt shall reject before upstream I/O.
3. Streamed and collected tool calls shall keep text, order and identifiers intact. If a reply cannot be represented, the frontend shall surface a protocol error.
4. The bare-model change shall ship only after custom tool support is on main or in the same merge.

## Requirement 3 — Request controls (#2215, #2216)

1. When an Anthropic client supplies thinking configuration, stop sequences, top-k or metadata.user_id, an Anthropic backend shall receive their documented values, including explicit disabled and adaptive modes.
2. When an OpenAI Chat client supplies stop, seed, sampling penalties, logit_bias, suffix or a message name, a Chat backend shall receive the supplied values, including explicit zeroes and empty values where valid.
3. If the Chat client requests multiple choices, AIProxer shall refuse with an error naming n unless it can return the requested choices.
4. When the target supports a control or a documented equivalent, AIProxer shall forward or translate it. If a control is softened or omitted, the interoperable policy shall emit a bounded degradation signal. The strict policy shall reject attempts that cannot preserve a requested control.

## Requirement 4 — Affinity hints (#2223)

1. When a client without proxy continuity headers supplies a configured protocol-native hint, and a stable authenticated principal is available, AIProxer shall derive the same affinity and grouping key on successive turns.
2. When two principals or tenants send the same hint, AIProxer shall derive distinct keys. Hints shall carry no authority to resume, authorize, retrieve, or reuse another session's state.
3. When session affinity is requested and there is no usable identity or hint, the interoperable behavior shall emit an operator-visible degradation and continue without stickiness. The existing explicitly configured refusal policy shall keep its meaning.

## Requirement 5 — Responses lifecycle and media fidelity (#2225, #2221)

1. When a Responses turn begins, AIProxer shall emit one opaque identifier, unique across turns including resumed turns, and preserve it throughout the response.
2. When the owner cancels an active interactive response, the interactive endpoint shall cancel that specific turn and return a Response resource. A guessed, expired, stale or foreign ID shall confer no authority over any turn.
3. When an Anthropic client sends URL image or document source, the Anthropic backend shall receive a URL reference. When a Chat client replays an assistant refusal, a Chat backend shall receive the refusal as such.
4. If the frontend refuses a recognized shape, its error shall name the specific field and cause without echoing credentials or user payloads.

## Deferred

The Deferred lists of the linked work orders apply. This includes arbitrary hosted tools, long-lived Responses storage, automatic secure-session resume, live-provider probes, unsupported audio and file identifiers, and broader changes to mid-history system message handling.
