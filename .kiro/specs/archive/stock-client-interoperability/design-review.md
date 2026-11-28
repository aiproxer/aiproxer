# Technical design review

**Decision: GO.** The approved requirements and design reuse the request-bound routing generation, candidate admission, and the existing session and cancellation authorities. The scope fits the delivery budget across separate work-order PRs. Each behavioral change needs mounted or normal-path proof and exact vendor-reference review.

## Routing and tool replay

The exact lookup and alias precedence are tied to the request's immutable registry publication. Native Batch keeps its established selector contract. Custom tool conversion uses attempt-local state and preserves the distinction between provider item identity and call identity. Custom tool replay must ship before a bare model activates it on stock clients.

## Controls and lifecycle

The existing reasoning policy remains scoped as documented. Apply the agreed strict behavior for the new controls and freeform projection through an explicit policy contract. Legacy sampling fields need version-appropriate provider tests. Chat suffix applies only if a compatible endpoint supports it.

The standard Responses mount serves create only on the review baseline. Enabling interactive cancellation depends on exact active-turn lookup and authenticated ownership checks. Use stored or live response state to build the result and preserve the principal-scoped continuation store. Verify that URL IDs cannot select another turn through headers or initiate a new A-leg.

## Integration sequencing

Implement the shared controls before the remaining Chat controls. Use the existing refusal content part where possible and carry only the compatibility surface that preserves eligible historical messages. Integration tests check the current main behavior alongside the new mounted paths.
