// Package limitdenial owns the rendered byte budget for the mandatory
// billed-cost limit-denial fields. The frontend renderer
// (internal/plugins/frontends/execerr) and the Enterprise budget producer
// (enterprise/internal/core/billing) must agree on this budget so every
// mandatory diagnostic survives rendering within MaxClientMessageBytes;
// boundary tests in both packages pin the two sides to the same totals.
package limitdenial
