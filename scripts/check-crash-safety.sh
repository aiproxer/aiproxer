#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
if [[ "${1:-}" == --staged ]]; then
	shift
	root="$(git rev-parse --show-toplevel)"
	enterprise="$(git -C "$root" ls-tree --name-only HEAD -- enterprise)"
	if [[ "$enterprise" == enterprise ]]; then
		export AIP_CRASH_SAFETY_REQUIRE_ENTERPRISE=1
	fi
	unmerged="$(git -C "$root" ls-files --unmerged)"
	[[ -z "$unmerged" ]] || {
		echo "crash-safety policy requires a resolved index" >&2
		exit 1
	}
	snapshot="$(mktemp -d "${TMPDIR:-/tmp}/aip-crash-safety-index.XXXXXX")"
	trap 'rm -rf "$snapshot"' EXIT
	git -C "$root" checkout-index --all --ignore-skip-worktree-bits --prefix="$snapshot/"
	cd "$snapshot"
	export GOWORK=off
	set -- -trimpath "$@"
fi

bash "$script_dir/run-named-go-tests.sh" ./internal/archtest '^TestCrashSafetyPolicy$' "$@"
