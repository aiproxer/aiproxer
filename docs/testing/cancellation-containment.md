# Cancellation and B-leg cleanup containment

The A-leg cancellation coordinator hands each registered B-leg to its existing
cleanup owner. A failing leg does not suppress sibling cleanup. Concurrent
cancellation callers either observe the first caller's cleanup result or reach
their own context deadline without claiming success.

A recovered application panic reports a typed failure with a static boundary
and operation, not the panic value. Cancel and Close are separate operations:
Close still starts after Cancel fails or runs out of budget. The attempt's
terminal owner still settles/releases authority and hands off provider evidence
that was already captured. A physical cancel mode describes the adapter
operation, not successful cleanup; a deadline or abandonment error remains a
failure even if an adapter reports a mode. A response that already finished is
not retracted due to a subsequent Close panic.

## After the deadline

The caller stops waiting after the existing deadline and bounded cleanup grace.
If either callback has not returned, `ErrCleanupAbandoned` identifies that
outstanding work. Its already-started worker still owns its callback and any
transport references in it; Go cannot stop a non-cooperative callback. A late
return has a private buffered result, so no receiver or extra waiter is needed.
Late results do not revise cancellation or authorize a second settlement.
An abandoned Close does not establish transport release, and an abandoned
Cancel does not establish provider acknowledgement.

This is a per-cleanup bound on waiting, not a process-wide bound on outstanding
work. Global admission/resource limits and the residual async ownership audit
are tracked in Enterprise issues #2044 (scalability), #2087 (residual
entrypoints), and #2090 (resource exhaustion/deployment limits).
