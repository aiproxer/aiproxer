# Configuration source integrity

This guide documents the filesystem boundary and local certification setup for fixed configuration sources. For the reload workflow and its outcomes, see [Runtime configuration reload](runtime-config-reload.md).

## Linux support boundary

Linux runtime comparison uses an inode lease only when the open configuration-file handle provides positive evidence for the ext4 kernel driver. Detection checks the handle's `statx` mount ID and device number, corroborates the ext4 filesystem magic from that same handle, and requires one matching `ext4` entry in `/proc/self/mountinfo` in the process's mount namespace. The proc entry must be visible, readable, complete, and unambiguous. Filesystem magic or a pathname match alone is insufficient.

The accepted source and each runtime candidate must have the ext4 lease and the same device major/minor. A candidate on a different device, or missing any required handle or mount evidence, fails closed with the existing source-integrity reload outcome. The implementation does not infer support from a path prefix or promise inode-lifetime guarantees for other Linux filesystems.

If a valid configuration can be read at startup but this lease evidence is unavailable, startup keeps the existing bounded-load behavior. A later runtime comparison that needs the lease fails closed with `source-integrity-failed`; the running configuration stays active. This distinction lets operators start on unsupported Linux storage while making runtime recovery behavior explicit.

## Lease lifetime and cleanup

On supported ext4 storage, the active configuration source keeps a read-only file descriptor open while its effective configuration is active. This pins the accepted inode so ext4 cannot reuse it during that lifetime. A rejected, canceled, or pre-publication candidate does not replace the active lease. After a successful source adoption, the prior lease closes when outstanding comparisons release their borrows.

Shutdown drains admitted reload work before requesting the active source's close. If the caller's `Host.Close` deadline expires while a reload or source borrow remains, close returns at the deadline and final cleanup stays armed. Releasing the last borrow completes it. A close failure is cached; later cleanup observes the same completion result instead of retrying the close.

Runtime results and safe diagnostics use the existing bounded source-integrity and cleanup vocabulary. They do not expose source paths, configuration contents, raw close errors, or panic values.

## Deployment checks

Use supported local storage for configuration files and validate configuration
before applying it. An unsupported or unidentifiable filesystem does not gain
the ext4 inode-uniqueness guarantee. Reload failures retain the previous active
configuration; inspect safe reload diagnostics rather than repeatedly replacing
the file blindly.

## Other platforms

Windows retains its existing `win-fileid` identity and runtime reload behavior. macOS and other platforms with existing adapters retain their current behavior; this change adds no identity-uniqueness guarantee for them. See [Runtime configuration reload](runtime-config-reload.md) for the operator reload contract.
