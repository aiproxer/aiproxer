#!/usr/bin/env bash
# Advisory only: never change the outcome of the surrounding commit checks.
set -u
if [[ "${AIP_COMMENT_ADVISORY:-1}" == "0" ]]; then
	exit 0
fi
root="$(git rev-parse --show-toplevel)" || { echo 'Comment advisory unavailable: cannot find Git root.' >&2; exit 0; }
cd "$root" || { echo 'Comment advisory unavailable: cannot enter Git root.' >&2; exit 0; }
if command -v timeout >/dev/null 2>&1; then
	timeout 20s go run ./tools/commentaudit -staged
else
	go run ./tools/commentaudit -staged
fi
status=$?
if [[ "$status" != 0 ]]; then
	echo "Comment advisory unavailable (exit $status); commit checks continue." >&2
fi
exit 0
