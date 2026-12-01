---
name: kiro-review-panel
description: Review a Kiro task implementation with a best-of-n panel of headless OpenCode reviewers and a judge. Use after an implementer finishes a task, after remediation, or before accepting a task as complete.
---

# kiro-review-panel

You are the controller: the panel performs the review, you launch it and act on
its verdict. `scripts/kiro-review.sh` runs reviewers from different model
families concurrently, then a stronger judge reviews independently with their
reports as unverified suggestions. Each panel agent follows the `kiro-review`
protocol. The roster — which model runs as r1, as r2 and as judge — comes from
the roster file the script reads, and from nowhere else: the container's `.env`
by default. The run logs where its roster came from.

## Steps

1. **Brief.** Name the spec (directory under `.kiro/specs/`) and the scope
   (task IDs, a range, or a short description). When you hold task context the
   panel cannot rediscover, write it to a file in scratch outside the repository:
   exact task text, requirement and design section numbers, `_Boundary:_`,
   validation commands, the implementer artifact path and relevant
   `## Implementation Notes`. Reuse earlier evidence to avoid repeating unrelated
   checks; a prior approval or deferral does not shield a reachable counterexample
   from review within the current scope.
2. **External protocol review.** For a task diff under
   `internal/plugins/frontends/` or `internal/plugins/backends/`, run the
   [external-protocol reviewer](#external-protocol-review) before acceptance.
3. **Launch** from the checkout under review, as a background command with no
   tool timeout. Use the runner's completion notification or one blocking wait.

   ```sh
   scripts/kiro-review.sh <spec> "<scope>" [--context /abs/scratch/context.md]
   ```

   Progress lives in `<RUN_DIR>/run.log`.
4. **Read the outcome.** Use `RUN_DIR=`, `VERDICT=`, `REPORT=` and, when written,
   `RESULT=` from stdout. Exit 0 is `APPROVED`, 3 is `REJECTED`, 1 is a
   failed run, 2 a usage error. Read the judge report at `REPORT` in full.
   Validate `RESULT` using `docs/agent-handoffs.md`. Record
   `REVIEWERS_DELIVERED` with the verdict and report degraded coverage when
   `REVIEW_COVERAGE=degraded`.

Done when you hold the judge's verdict, have read its report, and can state its
findings with severities and required remediation, or have recorded why the
panel produced no verdict. Accept an adapter diff only after its external
protocol review is also approved.

## Blocking Scope

One panel round by default; a second runs only for a blocking finding (correctness bugs including task-caused test failures, security/leakage, VISION violations, or missing/false verification evidence — see `kiro-review`).
The judge ranks "removable" findings (tests, abstractions, hardening the slice
does not need) alongside defects in its report; like all non-blocking findings,
they go to the Deferred list, never into a repair PR.

## When the panel fails

Exit 1, a missing `opencode` CLI or an unavailable model leaves the task
unreviewed. Report the cause from `run.log` and `<RUN_DIR>/<agent>/opencode.log`,
then obtain review from a fresh reviewer subagent briefed with
`.agents/skills/kiro-impl/templates/reviewer-prompt.md`, or leave acceptance
pending for a human. Review performed in your own context is self-review, never
independent approval.

For quota or model availability failures, use qualified routes on available
quota pools in the host-local roster named by `roster source:`. Keep the judge
role and check `REVIEWERS_DELIVERED` on the next required review. If the judge
produced a verdict, record the degraded panel coverage with it.

## External Protocol Review

Use the actual delivery base and checkout under review. Identify the affected
client surface and exact backend from the diff. Put the primary vendor API
reference URLs and relevant sections for each affected wire behavior in a
scratch file. Include real-client corpus fixture paths where they supply the
oracle, and issue links for intentional deviations. Give the reviewer the
sources even when the spec already states the expected behavior.

```sh
scripts/kiro-review.sh --protocol-only --base <base-ref> --protocol-references /abs/scratch/protocol-references.md
```

The runner checks the frontend and backend directories against the merge base,
including uncommitted and untracked adapter changes. It launches a fresh,
read-only reviewer whose question is “would a stock client sending this get the
same result as against the vendor?” Read the report at `REPORT` and retain it
with the reviewed revision, reference sections, and verdict. Exit 0 with
`VERDICT=SKIPPED` means the diff has no adapter paths. For an in-scope diff,
resolve blocking findings and obtain `VERDICT=APPROVED` on the revised input.

If the runner is unavailable, give a fresh independent reviewer the same diff,
references, stock-client question, and report requirements. Keep acceptance or
merge pending until there is a source-bound report covering the external
contract.
