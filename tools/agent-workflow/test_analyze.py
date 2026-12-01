import io
import json
import sqlite3
import tempfile
import unittest
from collections import Counter, defaultdict
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from analyze import activity_windows, add_transitions, count_calls, main, timeline
from codex_timing import attach_to_session, timing_events
from traces import Session, Span, classify, codex, opencode, pi, read_sessions, seconds, tool


EPOCH = 1796000000
REPO = "/repo"


def codex_event(offset, kind, **payload):
    return {"timestamp": EPOCH + offset, "type": "event_msg", "payload": {"type": kind, **payload}}


def codex_item(offset, kind, **payload):
    return {"timestamp": EPOCH + offset, "type": "response_item", "payload": {"type": kind, **payload}}


def pi_message(offset, role, **data):
    return {"type": "message", "timestamp": EPOCH + offset,
            "message": {"role": role, "timestamp": (EPOCH + offset) * 1000, **data}}


def model_message(offset, elapsed, tool_call=None, stop="toolUse"):
    entry = {"id": "tool", "type": "toolCall", "arguments": tool_call}
    return pi_message(offset, "assistant", durationMs=elapsed * 1000,
                      content=[entry] if tool_call else [], stopReason=stop)


def message_data(start, end):
    return {"time": {"created": start * 1000, "streamed": end * 1000, "completed": end * 1000},
            "content": [], "finish": "stop"}


def open_tool(start, end, tool_id="t"):
    return {"type": "tool", "id": tool_id, "name": "shell",
            "time": {"ran": start * 1000, "completed": end * 1000},
            "state": {"status": "completed", "input": {"command": "make local-ci"},
                      "metadata": {"exit": 1}, "content": [{"text": "FAIL example"}]}}


class WorkflowTests(unittest.TestCase):
    def test_codex_root_turn_matches_resume_and_background_process_only_blocks_during_call(self):
        rows = [
            codex_event(0, "task_started", turn_id="resume", root_turn_id="a"),
            codex_item(2, "custom_tool_call", call_id="0", name="exec"),
            codex_item(3, "custom_tool_call_output", call_id="0"),
            codex_item(9, "function_call", call_id="1", name="wait"),
            codex_event(10, "item_completed", started_at_ms=(EPOCH + 2) * 1000,
                        completed_at_ms=(EPOCH + 10) * 1000, item={
                            "type": "CommandExecution", "command": ["/bin/bash", "-lc", "go test ./foo"],
                            "exit_code": 0, "cwd": REPO, "duration": {"secs": 8},
                        }),
            codex_item(11, "function_call_output", call_id="1"),
            codex_event(12, "task_complete", turn_id="a", root_turn_id="a"),
            codex_event(900, "task_started", turn_id="b"),
            codex_event(910, "task_complete", turn_id="b"),
        ]
        session = codex(iter(rows), {"id": "session", "cwd": REPO})
        self.assertEqual(activity_windows(session, 30), [(EPOCH, EPOCH + 12), (EPOCH + 900, EPOCH + 910)])
        runs = timeline(session, activity_windows(session, 30), EPOCH, EPOCH + 13)
        self.assertEqual(sum(b - a for a, b, category in runs if category == "Verification"), 2)
        calls, _, _ = count_calls(session, EPOCH, EPOCH + 13)
        self.assertEqual(calls["Go test/build/vet"]["recorded_seconds"], 8)
        self.assertEqual(calls["Go test/build/vet"]["calls"], 1)

    def test_pi_duration_boundaries_and_nested_batch(self):
        rows = [
            pi_message(0, "user"), model_message(1, 2, {"command": "echo x"}),
            pi_message(6, "toolResult", durationMs=3000, toolName="codemode", toolCallId="tool",
                       nestedCalls={"calls": [
                           {"name": "bash", "arguments": {"command": "go test ./foo"}, "durationMs": 1500, "status": "ok"},
                           {"name": "read", "arguments": {"path": "AGENTS.md"}, "durationMs": 500, "status": "ok"},
                       ]}),
            model_message(7, 2, stop="stop"), pi_message(11, "user"), model_message(12, 1, stop="stop"),
        ]
        session = pi(iter(rows), {"id": "pi", "cwd": REPO})
        windows = activity_windows(session, 30)
        self.assertEqual(windows, [(EPOCH + 1, EPOCH + 9), (EPOCH + 12, EPOCH + 13)])
        self.assertIn((EPOCH + 3, EPOCH + 6, "Batch tool"), timeline(session, windows, EPOCH, EPOCH + 20))
        calls, _, _ = count_calls(session, EPOCH, EPOCH + 20)
        self.assertEqual(calls["Go test/build/vet"]["recorded_seconds"], 1.5)
        self.assertEqual(calls["Workflow instructions"]["calls"], 1)

    def test_opencode_embedded_and_separate_parts_and_fork(self):
        with sqlite3.connect(":memory:") as db:
            db.executescript("""
                CREATE TABLE session_v2 (
                  id TEXT, directory TEXT, parent_id TEXT, fork_session_id TEXT,
                  title TEXT, time_created INTEGER, time_updated INTEGER);
                CREATE TABLE session_message (
                  session_id TEXT, type TEXT, time_created INTEGER, seq INTEGER, data TEXT);
                CREATE TABLE session_part (session_id TEXT, type TEXT, data TEXT);
            """)
            for sid, folder, fork in [("s", "/repo/branch", None), ("fork", "/repo", "s"),
                                      ("unrelated", "/repo-copy", None)]:
                db.execute("INSERT INTO session_v2 VALUES (?, ?, NULL, ?, ?, ?, ?)",
                           (sid, folder, fork, "kiro-review synthetic [r1]", EPOCH * 1000, (EPOCH + 50) * 1000))
            msg = message_data(EPOCH, EPOCH + 3)
            msg["content"] = [open_tool(EPOCH + 2, EPOCH + 4)]
            db.execute("INSERT INTO session_message VALUES ('s', 'assistant', ?, 1, ?)",
                       (EPOCH * 1000, json.dumps(msg)))
            for entry in [msg["content"][0], open_tool(EPOCH + 4, EPOCH + 6, "separate")]:
                db.execute("INSERT INTO session_part VALUES ('s', 'tool', ?)", (json.dumps(entry),))
            counters = Counter()
            [session] = opencode(db, REPO, EPOCH, EPOCH + 10, counters)
            self.assertEqual(counters["OpenCode forks excluded"], 1)
            self.assertEqual(session.workload, "Kiro review panel")
            calls, failures, _ = count_calls(session, EPOCH, EPOCH + 10)
            self.assertEqual(calls["Local CI"]["calls"], 2)
            self.assertEqual(failures["Test or build failure"]["recorded_seconds"], 4)

    def test_legacy_opencode_native_state_time(self):
        with sqlite3.connect(":memory:") as db:
            db.executescript("""
                CREATE TABLE session (id TEXT, directory TEXT, parent_id TEXT, title TEXT,
                                      time_created INTEGER, time_updated INTEGER);
                CREATE TABLE message (id TEXT, session_id TEXT, time_created INTEGER, data TEXT);
                CREATE TABLE part (session_id TEXT, data TEXT);
            """)
            db.execute("INSERT INTO session VALUES ('a', '/repo', 'p', '', ?, ?)",
                       (EPOCH * 1000, (EPOCH + 50) * 1000))
            entry = {"type": "tool", "tool": "bash", "state": {
                "status": "completed", "input": {"command": "go test ./..."},
                "time": {"start": EPOCH * 1000, "end": (EPOCH + 5) * 1000},
                "metadata": {"exit": 0},
            }}
            db.execute("INSERT INTO part VALUES ('a', ?)", (json.dumps(entry),))
            [session] = opencode(db, REPO, EPOCH, EPOCH + 10, Counter())
            self.assertEqual((session.role, session.origin), ("child", "legacy SQLite"))
            self.assertEqual(session.spans[0].family, "Whole-module verification")

    def test_parallel_union_clip_and_repeats(self):
        session = Session("Pi", "sample", "primary", "jsonl")
        session.spans = [
            tool(1, 3, "bash", {"command": "go test ./foo"}, REPO, 0),
            tool(4, 8, "bash", {"command": "go test ./foo"}, REPO, 0),
            tool(5, 6, "read", {"path": "a.go"}, REPO, 0),
            tool(10, 11, "edit", {}, REPO, 0),
            tool(13, 14, "bash", {"command": "go test ./foo"}, REPO, 0),
        ]
        runs = timeline(session, activity_windows(session, 0), 2, 14)
        self.assertIn((5, 6, "Parallel tools"), runs)
        self.assertEqual(sum(b - a for a, b, _ in runs), 7)
        calls, _, _ = count_calls(session, 2, 14)
        self.assertEqual(calls["Go test/build/vet"]["repeat_calls"], 1)
        self.assertEqual(calls["Go test/build/vet"]["repeat_seconds"], 4)
        self.assertEqual(calls["Go test/build/vet"]["calls"], 2)

    def test_broad_verification_uses_executed_commands_and_scope(self):
        for command, expected in {
            "cd /checkout && make local-ci": "Local CI",
            "bash scripts/local-ci.sh --run origin/main": "Local CI",
            "make qa": "Broad verification bundle",
            "make test-quick": "Whole-module verification",
            "timeout 45 go test -count=1 ./...": "Whole-module verification",
            "make dev-test PKGS='./...'": "Whole-module verification",
            "make dev-test-changed DEV_PLAN=1 DEV_FULL=1": "Focused/layered make check",
            "make lint": "Repository-wide verification lane",
            "bash scripts/lint-all-modules.sh --changed": "Unclassified shell",
            "make dev-test PKGS='./internal/...'": "Focused/layered make check",
            "go test ./internal/...": "Go test/build/vet",
            "make local-ci LOCAL_CI_PLAN=1": "Unclassified shell",
            "rg 'make test-quick|make lint'": "Shell inspection",
        }.items():
            with self.subTest(command=command):
                self.assertEqual(classify("bash", {"command": command})[1], expected)

    def test_codex_timing_capture_allowlist_and_pairing(self):
        def event(at, name, **values):
            attrs = {"event.name": name, "conversation.id": "private-thread", "user.email": "private@example", **values}
            return {"timeUnixNano": str(at * 10**9),
                    "attributes": [{"key": k, "value": {"stringValue": v}} for k, v in attrs.items()]}

        packet = {"resourceLogs": [{"scopeLogs": [{"logRecords": [
            event(EPOCH + 1, "codex.websocket_request", duration_ms="3", success="true"),
            event(EPOCH + 3, "codex.turn_ttft", duration_ms="1700"),
            event(EPOCH + 5, "codex.sse_event", **{"event.kind": "response.completed", "ttft_ms": "1200"}),
            event(EPOCH + 12, "codex.websocket_request", duration_ms="9", success="true"),
            event(EPOCH + 13, "codex.websocket_request", duration_ms="9", success="true"),
            event(EPOCH + 15, "codex.sse_event", **{"event.kind": "response.completed", "ttft_ms": "1000"}),
            event(EPOCH + 18, "codex.user_prompt", prompt="private prompt"),
        ]}]}]}
        samples = list(timing_events(packet))
        self.assertEqual(len(samples), 6)
        self.assertNotIn("private", json.dumps(samples))
        session = Session("Codex", "sample", "primary", "cli", windows=[(EPOCH, EPOCH + 20)])
        attach_to_session(session, samples, EPOCH, EPOCH + 30)
        [exchange] = session.spans
        self.assertEqual(exchange.category, "Model exchange")
        self.assertAlmostEqual(exchange.end - exchange.start, 4.003, places=5)
        self.assertEqual(session.samples["Turn to first token"], [1.7])
        self.assertEqual(session.samples["Stream to first token"], [1.2, 1.0])
        self.assertEqual(session.coverage["Codex streams without an unambiguous request"], 1)

    def test_graph_bridges_bookkeeping_gaps_within_activity_but_respects_breaks(self):
        edges = defaultdict(Counter)
        add_transitions(edges, [(0, 3, "Model exchange"), (3, 4, "Between recorded events"),
                                (4, 8, "Verification"), (10, 11, "Editing")],
                        omit="Between recorded events")
        self.assertEqual(edges["Model exchange", "Verification"], {"count": 1, "seconds": 4})
        self.assertEqual(edges["Start", "Editing"], {"count": 1, "seconds": 1})
        self.assertNotIn(("Verification", "Editing"), edges)

    def test_cli_writes_redacted_artifacts(self):
        with tempfile.TemporaryDirectory() as directory:
            p = Path(directory)
            trace = p / "session.jsonl"
            out = p / "output"
            trace.write_text("\n".join(json.dumps(row) for row in [
                {"type": "session", "id": "private-id", "cwd": REPO, "timestamp": EPOCH},
                pi_message(0, "user", content="secret-user-text"),
                model_message(1, 2, {"command": "go test ./private-package"}),
                pi_message(4, "toolResult", durationMs=1000, toolName="bash", toolCallId="tool",
                           content=[{"text": "secret-output"}]),
            ]) + "\n{", encoding="utf-8")
            options = ["--repo", REPO, "--since", "2026-01-01", "--until", "2027-01-01",
                       "--codex", str(p / "absent"), "--pi", str(trace),
                       "--opencode", str(p / "unused.db"), "--out", str(out)]
            with patch("analyze.shutil.which", return_value=None), patch("sys.stdout", new=io.StringIO()):
                main(options)
            for artifact in out.iterdir():
                data = artifact.read_text()
                for secret in ("secret-user-text", "secret-output", "private-id", "private-package"):
                    self.assertNotIn(secret, data)
            data = json.loads((out / "metrics.json").read_text())
            self.assertEqual(data["inputs"]["invalid JSONL records"], 1)
            self.assertEqual(data["totals"]["Pi"]["active_seconds"], 3)
            self.assertIn("(pi.dot)", (out / "report.md").read_text())


if __name__ == "__main__":
    unittest.main()
