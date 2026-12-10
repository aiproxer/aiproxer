# Hashing and crypto acceleration

AIProxer uses a single hashing policy: SHA-2 for security functions, fast non-security hashes only for suitable in-process uses, and fixed, versioned algorithms for fingerprints crossing process boundaries. Hardware acceleration does not change digest formats.

At server startup, look for the structured `crypto startup diagnostic` log record:

- `fips_enabled` and `fips_enforced` report the Go FIPS 140 runtime state. These are not an assertion of whole-product FIPS certification; Go's enforcement does not cover third-party crypto implementations.
- `sha_acceleration` reports `visible`, `not_visible`, or `unknown`. Linux amd64 checks the `sha_ni` flag in `/proc/cpuinfo`; arm64 checks SHA2 hardware capability. Other platforms, unreadable CPU information, or missing flags report `unknown`.

Hashing cost can be much higher without SHA acceleration, especially for large request bodies. On an x86 VM, ensure the CPU model exposes SHA-NI to the guest (for example, host-passthrough or a model with `sha-ni`, where supported by the host and hypervisor). Check CPU feature visibility from inside the guest and restart the server to see the new diagnostic. A visible flag indicates hardware capability, not proof that every hash operation uses an accelerated implementation.

Missing or unknown visibility produces a warning with a pointer to this note; it does not block startup or change the hashing algorithm. When acceleration is visible, the diagnostic is logged at info level. Both respect the configured logging level.
