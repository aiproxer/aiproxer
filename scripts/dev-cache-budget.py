#!/usr/bin/env python3
"""Trim the default Go and golangci-lint caches under the guard's cache lock."""

import os
from pathlib import Path
import re
import stat
import sys


def cache_entries(root, marker):
    if not root.is_dir():
        return
    root_info = root.stat()
    if root.resolve() != root or root_info.st_uid != os.getuid():
        raise ValueError(f"cache must be a physical directory owned by this user: {root}")
    for line in Path("/proc/self/mountinfo").read_text().splitlines():
        mount = re.sub(r"\\([0-7]{3})", lambda match: chr(int(match[1], 8)), line.split()[4])
        if mount == str(root) or mount.startswith(f"{root}/"):
            raise ValueError(f"cache contains a mount: {mount}")
    readme = root / "README"
    if readme.is_symlink() or not readme.is_file():
        raise ValueError(f"unrecognized cache: {root}")
    with readme.open("rb") as stream:
        if stream.readline(len(marker) + 2).rstrip(b"\n") != marker:
            raise ValueError(f"unrecognized cache: {root}")
    for bucket in root.iterdir():
        if not re.fullmatch(r"[a-f0-9]{2}", bucket.name) or bucket.is_symlink() or not bucket.is_dir():
            continue
        for entry in bucket.iterdir():
            if not re.fullmatch(bucket.name + r"[a-f0-9]{62}-[ad]", entry.name):
                continue
            info = entry.lstat()
            if info.st_dev != root_info.st_dev or info.st_uid != root_info.st_uid:
                continue
            if stat.S_ISREG(info.st_mode) and info.st_nlink == 1:
                yield info.st_mtime_ns, info.st_blocks * 512, entry, None
            elif stat.S_ISDIR(info.st_mode) and entry.name.endswith("-d"):
                children = list(entry.iterdir())
                if len(children) != 1:
                    continue
                binary = children[0]
                binary_info = binary.lstat()
                if (stat.S_ISREG(binary_info.st_mode) and binary_info.st_nlink == 1
                        and binary_info.st_dev == info.st_dev and binary_info.st_uid == info.st_uid):
                    yield (max(info.st_mtime_ns, binary_info.st_mtime_ns),
                           (info.st_blocks + binary_info.st_blocks) * 512, entry, binary)


def active_cache_tools():
    for process in Path("/proc").iterdir():
        if not process.name.isdecimal():
            continue
        try:
            if process.stat().st_uid != os.getuid():
                continue
            name = Path(os.readlink(process / "exe")).name.removesuffix(" (deleted)")
        except FileNotFoundError:
            continue
        except PermissionError:
            try:
                name = (process / "comm").read_text().strip()
            except FileNotFoundError:
                continue
        if name in ("go", "golangci-lint"):
            return True
    return False


def trim(root, target, marker):
    if target == 0:
        return
    entries = list(cache_entries(root, marker))
    total = sum(size for _, size, _, _ in entries)
    if total <= target + target // 8 or active_cache_tools():
        return
    before = total
    for _, size, entry, binary in sorted(entries):
        if total <= target:
            break
        if binary is None:
            entry.unlink()
        else:
            binary.unlink()
            entry.rmdir()
        total -= size
    gib = 1024 ** 3
    print(f"go guard: {root.name} reclaimed {(before - total) / 1024**2:.0f} MiB "
          f"({total / gib:.2f} GiB retained).", file=sys.stderr)


def main():
    if os.environ.get("AIP_GO_CACHE_HELD") != "exclusive":
        raise ValueError("the exclusive Go cache lock is required")
    root = Path(os.environ.get("XDG_CACHE_HOME") or Path.home() / ".cache")
    go_mib = int(os.environ.get("AIP_GO_CACHE_MIB", "24576"))
    lint_mib = int(os.environ.get("AIP_LINT_CACHE_MIB", "1024"))
    if min(go_mib, lint_mib) < 0:
        raise ValueError("cache budgets must be nonnegative MiB")
    mib = 1024 ** 2
    trim(root / "go-build", go_mib * mib, b"This directory holds cached build artifacts from the Go build system.")
    trim(root / "golangci-lint", lint_mib * mib, b"This directory holds cached build artifacts from golangci-lint.")


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError) as exc:
        sys.exit(f"go guard: cache budget check failed: {exc}")
