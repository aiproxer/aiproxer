# Optional canonical tool validation

This SDK/runtime contract is additive. No feature or configuration is enabled by
these interfaces. Agent Shield enforcement and generation compatibility proof
remain distinct from enforcement enrollment.

## Post-bind generation validation

An enabled feature may set `FeatureBundle.ValidateGeneration`. The shared
startup/reload compiler retains it with the configured instance ID and invokes
it after effective hook/plane binding and HTTP composition, before ledger
transfer or publication. Errors and panics roll back the unpublished candidate;
a rejected reload leaves the serving generation intact. No callback means no
participant-fact collection.

`feature.GenerationView` supplies detached, content-free facts in execution
order. It includes optional validation/release roles and the existing opaque
native binding identity; that identity alone proves neither tool preservation
nor enforcement readiness. `toolcall.OutputPreserver` certifies **both** exact
preservation of existing tool fragments and inability to synthesize executable
tools from non-tool events. Request-only `NativeRequestNoop` is insufficient.
The actual response implementations of `parts-noop` and `tool-reactor-noop`
declare pass-through.

When validation is present, mounted frontends receive a synchronous compile-only
`FrontendMountOptions.ReportEgress` collector. Report the selected egress, not a
registered factory. Every enabled instance is reconciled against the reports;
missing, nil or negative declarations remain unproven, and a later positive
report cannot erase an earlier negative one. Uncertified frontend egress remains unknown, not an implicit certificate.
Stock Chat and Messages canonical handlers declare preservation; the selected
Messages hybrid handler remains unproven. Responses certifies only
`namespace_tools: reject`: namespace restoration changes tool names after the
canonical release fence and cannot claim exact preservation.

Agent Shield retains its finalized tool proof on the same generation-local
engine captured by the protected admin mount. Foundation compatibility remains
required for every override; the additional complete tool proof is required
only for a `public-agent` target. A distribution that attaches its own last completed-call finalizer, release
policy and release observer supplies them through the existing planes. Configured
`public-agent` enforcement requires the complete positive post-bind proof;
observe-only generations retain negative proof for override refusal. The
callback does not itself enroll a turn.

## Turn enrollment and completed calls

A finalizer may implement `toolcall.TurnValidator`. Runtime selects it from the
admitted turn's `policydecision.Turn`, on the pinned request generation, before
candidate provider effects. Returning false removes both the finalizer and its
buffering requirement for that turn. A missing required binding or an enrollment
error denies before upstream work.

An enrolled validator must be last, cover every tool call, and declare mandatory
complete buffering with `OverflowReject` and a valid SDK bound. Ordinary
finalizers keep their own bounds and existing fallback semantics. Non-enrolled
validators add no assembly or refusal. Enrollment does not activate steering or
self-correction; existing required-steer fail-closed behavior is unchanged.

Only a complete JSON function-call lifecycle, after ordinary repair/expansion/name
correction, can earn approval. Core checks lifecycle identity, duplicates,
completeness and the final catalog name. The last validator must return a usable
`ActionPass`. Rejections may carry content-free `toolcall.ValidationEvidence`;
runtime owns accepted denial publication and the client receives a fixed safe
policy-denied error. Cancellation retains its original terminal cause.

## Private provenance

Core queues an unexported receipt beside each certified fragment. It binds the
private attempt identity, frozen trace/B-leg identity, effective name, argument
digest, exact canonical event and fragment order. Metadata exposes a detached
`toolpolicy.Meta.Approval` only while that queued event remains exact. This value
is information, not an authorization token: matching provider call IDs/names,
copying metadata, or synthesizing a matching event cannot mint a receipt.

Gate buffering and private completion publication retain sidecars by position.
Effective gate replacement discards them; replay of the original retains them.
The small immutable attempt validation binding survives provider teardown for
private delivery without retaining assembler buffers or adding a lifecycle owner.
Tool-bearing canonical items are checked too: an item without a certified
lifecycle receipt is denied on an enrolled turn. Ordinary item delivery is
unchanged when there is no enrollment.

## Canonical release and effects

An optional `toolpolicy.ReleasePolicy` on an existing tool-policy participant runs
only on enrolled turns. Exactly one bound tool-policy participant may implement
this effect-owning capability. Runtime rejects multiple release authorities before
invoking any of them; compose rules inside the single authority, not as sequential
state reservations across participants. `ValidateRelease` is synchronous, bounded
and read-only.
Completion preflight may validate an entire candidate and publish a terminating
denial, but never accepts release effects or publishes an allowed release.
`AcceptRelease` belongs to actual canonical delivery and may atomically check and
reserve accepted state. Failure is binding even after downstream commitment.
Runtime, not participants, publishes the typed accepted result at
`tool_event_reaction` (denials use `deny` / `none`).

The existing response owner checks the final event after response hooks, gate
replacement, mandatory recording/identity checks and compaction preservation.
It checks again in private drain even when `finalObserved` skips the earlier
read-only preflight observer. Rejected events reach no committed compaction
observation, PTC traffic, client accumulator, affinity or after-release
notification. Existing completion fences, recorder ownership, terminalization
and recovery remain in place. Conservative state reservations may survive a
cancellation after acceptance; acceptance is not a transport acknowledgement.

## Read-only released observation

An observer implementing `response.ReleaseObserver` receives its ordinary
`Observe` or `StreamDecisionObserver.ObserveDecision` callback at canonical
release instead of preflight. It sees every released event in order, including
release-synthesized events and usage. Runtime bounds the payload and supplies a
deep copy after binding release permits delivery. Errors cannot alter delivery;
the existing observer session retains exactly-once `Finish` ownership. Ordinary
successful terminalization finishes legacy observers at their existing timing,
retaining release-only observers until actual finish delivery. Abort or close
cleans any retained slots even if accounting already terminalized the attempt.

A release-only factory should implement the same marker so errors during `Open`
are isolated even if its ordinary factory mode was fail-closed. Observation is
never approval, and these interfaces do not establish frontend preservation or
generation compatibility. Those proofs must precede any enforcing enrollment.
