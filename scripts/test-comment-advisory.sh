#!/usr/bin/env bash
set -euo pipefail
root="$(git rev-parse --show-toplevel)"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/comment-advisory.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
printf '#!/usr/bin/env bash\necho fake-advisory-error >&2\nexit 7\n' > "$tmp/bin/go"
printf '#!/usr/bin/env bash\nshift\nexec "$@"\n' > "$tmp/bin/timeout"
chmod +x "$tmp/bin/go" "$tmp/bin/timeout"
PATH="$tmp/bin:$PATH" bash "$root/scripts/comment-advisory.sh" >"$tmp/output" 2>&1
grep -q 'fake-advisory-error' "$tmp/output"
grep -q 'commit checks continue' "$tmp/output"
AIP_COMMENT_ADVISORY=0 PATH="$tmp/bin:$PATH" bash "$root/scripts/comment-advisory.sh" >"$tmp/output" 2>&1
[[ ! -s "$tmp/output" ]]
echo 'comment advisory fail-open and opt-out: PASS'
