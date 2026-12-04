# Agent workflow timing

Run from the checkout with Python 3.10 or later. Set `--repo` to the project container to include sessions started in its checkouts and worktrees. A narrower path limits the scan to that checkout.

```bash
python3 -B tools/agent-workflow/analyze.py \
  --repo /absolute/path/to/project-container \
  --since 2026-11-24 --until 2026-12-01 \
  --out /absolute/path/to/new/evidence-directory
```

Dates and timestamps without offsets use UTC. The interval includes the start and excludes the end. Use a new output directory outside the checkout for each run. Input paths can be overridden with repeatable `--codex`, `--pi`, and `--opencode` flags.

| Harness | Default input | Timing signal |
| --- | --- | --- |
| Codex | `$CODEX_HOME/sessions` and `archived_sessions`, falling back to `~/.codex` | Task boundaries, tool call/result pairs and command execution events. Includes CLI, IDE and child rollouts when present. |
| Pi | `~/.pi/agent/sessions` | Message timestamps and recorded model and tool durations. CodeMode batches also contribute nested tool durations when supplied. |
| OpenCode | `opencode/opencode.db` under `$XDG_DATA_HOME`, falling back to `~/.local/share` | Message stream and tool execution intervals from SQLite. Supports inline and separate parts in the observed current schema and the legacy message/part schema. |

The script reads OpenCode's database through a read-only SQLite connection that can see the WAL. It selects by session directory and skips OpenCode forks whose copied history could duplicate work. Codex and Pi selection uses the session header's working directory. Running a command against the project from a session started elsewhere may fall outside this scope. Sessions active in multiple reporting periods can appear in both. The outputs contain elapsed times, coarse labels and hashed session IDs. Prompt text, command arguments, code, paths from traces and raw tool outputs stay local to the readers.

## Optional Codex timing

Wrap a Codex CLI session when you need first-token and request/stream timing.
Keep the ordinary rollout so the analyzer can join timings to the recorded turn.

```bash
python3 -B tools/agent-workflow/codex_timing.py --out /scratch/codex-timing.jsonl -- exec
python3 -B tools/agent-workflow/analyze.py \
  --repo /absolute/path/to/checkout --since 2026-12-01 \
  --codex-timing /scratch/codex-timing.jsonl --out /scratch/workflow-report
```

The wrapper uses per-process [Codex OTLP configuration](https://developers.openai.com/codex/config-advanced).
It opens a loopback listener for that process and persists only hashed
conversation IDs, timing fields and event kinds. The analyzer attributes
an exchange where a WebSocket request and stream completion pair uniquely
inside one recorded turn. It reports client first-token durations by sample
count, median and p90. Unmatched intervals remain unattributed.

## Read the results

- `report.md` lists foreground categories, recognized broad verification calls, failure signals and input coverage. `metrics.json` includes the full transition counts, primary-session totals, per-session evidence and up to ten recorded calls of five minutes or more per session. `daily.csv` groups foreground session seconds by UTC day, harness and role.
- Each harness gets a Graphviz DOT graph, plus an SVG when `dot` is installed. A node shows total session time in that category. An edge labels the count of adjacent category runs and their cumulative destination time. Sub-threshold gaps between events remain in the time tables and are skipped in diagram transitions. The graph displays the highest-time edges and links to the end of activity. The JSON contains all edges.
- Foreground interval accounting assigns each instant in a session one category. Tool activity takes precedence when instrumented spans overlap. Simultaneous tool categories at the same priority are grouped as parallel tools. Session activity sums sessions. Covered wall time unions their activity intervals, including parallel child work.
- Codex retains the recorded task duration and assigns shell process time to foreground only where a tool call envelope overlaps it. Remaining turn time is unattributed. Pi and OpenCode activity joins consecutive spans across at most `--gap-seconds` (30 by default), with user, idle or completed assistant boundaries preventing bridges. A Pi batch with multiple nested durations retains one foreground envelope because the nested start order is unavailable. OpenCode counts model exchange only through the stream boundary when recorded.
- Tool family durations are a separate measurement. They may overlap one another and include background work, failed calls, or time before an abort. A repeated call uses the exact shell text and effective directory, or the same read tool and arguments, after a previous successful call with no intervening recognized mutation in that session. Shell bundles, parallel edits, external state and evidence changes can affect this heuristic. Failure categories depend on recorded status and retained output. A nonzero `rg` for no match is one example of a tool error with no implication for code quality.
- The outputs describe recorded activity. Matched task cohorts with comparable scopes, outcome artifacts and change risk are needed for causal comparisons or review-quality claims.

Broad verification includes the named local CI entry point, bundled targets
such as `make test` and `make qa`, whole-module passes such as `make test-quick`
or `go test ./...`, and explicit repository-wide lanes such as full lint and
database parity. It measures recognized commands. To review a complete scope
assembled across workers, correlate the worktree and time window with the
delivery inventory and its recorded evidence.

Run the fixture tests with `python3 -B -m unittest discover -s tools/agent-workflow -v`.
