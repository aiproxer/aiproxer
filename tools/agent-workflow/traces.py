"""Read local harness traces and retain only timing and allowlisted classifications."""

import hashlib
import json
import os
import re
import sqlite3
from collections import Counter, defaultdict
from dataclasses import dataclass, field
from datetime import datetime
from pathlib import Path


def seconds(value):
    """Trace timestamps are ISO-8601 strings or Unix seconds/milliseconds."""
    if isinstance(value, (int, float)):
        return value / 1000 if value > 10**11 else float(value)
    if isinstance(value, str):
        try:
            return datetime.fromisoformat(value.replace("Z", "+00:00")).timestamp()
        except ValueError:
            pass
    return None


def milliseconds(value):
    if isinstance(value, (int, float)) and 0 <= value < float("inf"):
        return value / 1000
    return None


def digest(*values):
    return hashlib.sha256(json.dumps(values, sort_keys=True).encode()).hexdigest()[:16]


def object_value(value):
    if isinstance(value, str):
        try:
            value = json.loads(value)
        except ValueError:
            return {}
    return value if isinstance(value, dict) else {}


def text_content(value):
    if isinstance(value, str):
        return value
    if not isinstance(value, list):
        return ""
    return "\n".join(part["text"] for part in value
                     if isinstance(part, dict) and isinstance(part.get("text"), str))


def within(path, root):
    if not isinstance(path, str) or not path:
        return False
    path = os.path.normpath(path)
    return path == root or path.startswith(root.rstrip(os.sep) + os.sep)


SHELL_COMMAND = r"(?:^|[;&|\n])\s*(?:(?:[A-Za-z_]\w*=[^\s;&|]+|env|time|timeout\s+[\w.]+)\s+)*"
MAKE = SHELL_COMMAND + r"make\s+(?:(?:-C\s+\S+|[A-Za-z_]\w*=[^\s;&|]+)\s+)*"
GO = SHELL_COMMAND + r"go\s+(?:-C\s+\S+\s+)?"
SCRIPT = SHELL_COMMAND + r"(?:(?:ba)?sh\s+)?(?:\./)?scripts/"
LOCAL_CI_PLAN = re.compile(r"\bLOCAL_CI_PLAN=(?:1|'1'|\"1\")(?=\s|$|[;&|])")
WHOLE_MODULE = r"[^;&|\n]*?(?<!\S)[\"']?\./\.\.\.[\"']?(?=\s|$|[;&|])"
BROAD_CHECKS = {
    "Local CI": re.compile(MAKE + r"local-ci(?=\s|$|[;&|])|" + SCRIPT + r"local-ci\.sh\s+--run\b"),
    "Broad verification bundle": re.compile(MAKE + r"(?:test|qa|precommit-full)(?=\s|$|[;&|])"),
    "Whole-module verification": re.compile(
        MAKE + r"(?:test-unit|test-quick|vet)(?=\s|$|[;&|])|"
        + GO + r"(?:test|build|vet)\s+" + WHOLE_MODULE + "|"
        + MAKE + r"dev-test(?:-changed)?\s+(?![^;&|\n]*\bDEV_PLAN=1\b)[^;&|\n]*?\b(?:PKGS=[\"']?\./\.\.\.[\"']?|DEV_FULL=1)(?=\s|$|[;&|])"
    ),
    "Repository-wide verification lane": re.compile(
        MAKE + r"(?:lint|lint-advisory|parity-checks|test-db-parity(?:-sqlite|-postgres-direct)?)(?=\s|$|[;&|])|"
        + SCRIPT + r"lint-all-modules\.sh(?=\s|$|[;&|])(?!(?:[^;&|\n]*)(?:--changed|--base))|"
        + SCRIPT + r"ci-(?:root|oss)-suite\.sh\s+all\b"
    ),
}


def broad_family(command):
    return next((label for label, pattern in BROAD_CHECKS.items()
                 if pattern.search(command) and (label != "Local CI" or not LOCAL_CI_PLAN.search(command))), "")


# The order resolves compound shell calls conservatively, with mutating gates
# ahead of the read-only status checks often bundled into those calls.
COMMANDS = [(category, family, re.compile(pattern)) for category, family, pattern in [
    ("Commit gate", "Git commit", r"git\b[^;&|\n]{0,240}\bcommit(?=\s|$)"),
    ("Verification", "Focused/layered make check", r"\bmake\s+(dev-test(?:-changed)?|dev-build|dev-lint|dev-contract-check|dev-verify[\w-]*|test-changed|lint-changed)\b"),
    ("Verification", "Go test/build/vet", r"\bgo\s+(test|build|vet)\b"),
    ("Verification", "Lint and policy checks", r"\b(?:golangci-lint|ruff|pytest|kirocheck|kirospec-check|devcheck|go\s+fmt|gofmt)\b|\b(?:python\S*\s+-m\s+unittest|git\s+diff\s+--check)\b"),
    ("Review", "Reviewer launch", r"\b(?:opencode|codex|pi)\s+(?:run|exec|review)\b|\b(?:kiro-review\.sh|review-panel\.sh)\b"),
    ("Delivery", "Push, merge, or PR write", r"\bgit\b[^;&|\n]{0,240}\b(?:push|merge|rebase|fetch|pull)\b|\bgh\s+(?:pr\s+(?:create|merge|edit|comment|close|reopen|ready)|run\s+(?:rerun|cancel))\b"),
    ("Delivery", "PR and CI status", r"\bgh\s+(?:pr\s+(?:view|list|diff|status|checks)|run\s+(?:view|list|watch)|api)\b|\bmake\s+pr-(?:status|watch)\b|(?:^|[\s/])pr-(?:status|watch)\.sh\b"),
    ("Wait and coordination", "Shell wait or poll", r"(?:^|[;&|\n]\s*|\b(?:do|then)\s+)\s*(?:sleep|wait)(?:\s|$)"),
    ("Workflow administration", "Evidence and closeout", r"\b(?:go\s+run\s+[^;&|\n]*?tools/handoff|handoff\s+(?:check|closeout|verify|record|guard|snapshot|assemble)|make\s+dev-delivery-plan|agent-closeout\.sh)\b"),
    ("Setup and indexing", "Worktree and development setup", r"\bgit\b[^;&|\n]{0,240}\bworktree\b|\b(?:worktree-create|worktree-remove|dev-setup|dev-doctor|hooks-install)(?:\.sh)?\b"),
    ("Setup and indexing", "CodeGraph index", r"\bcodegraph\s+(?:init|sync|index)\b"),
    ("Editing", "Shell edit", r"(?:^|[;&|\n]\s*)\s*(?:apply_patch|rm|mv|cp|mkdir|touch)\b|\bsed\b[^;&|\n]*\s-i(?:\s|$)|\bgit\b[^;&|\n]{0,240}\b(?:add|restore|reset|checkout|switch|cherry-pick|stash)\b"),
    ("Exploration", "Workflow instructions", r"\b(?:AGENTS\.md|SKILL\.md|agent-workflow\.md|development-iteration\.md|agent-handoffs\.md|\.kiro/steering/[^\s]+)\b"),
    ("Exploration", "CodeGraph query", r"\bcodegraph\s+(?:explore|query|context|status|callers|callees)\b"),
    ("Exploration", "Git inspection", r"\bgit\b[^;&|\n]{0,240}\b(?:status|diff|log|show|rev-parse|ls-files|branch|remote)\b"),
    ("Exploration", "Shell inspection", r"(?:^|[;&|\n]\s*)\s*(?:cat|rg|grep|find|ls|sed|head|tail|nl|wc|pwd|stat|du|ps)\b"),
]]

FAILURES = [(name, re.compile(pattern, re.I | re.M)) for name, pattern in [
    ("Resource queue or lock", r"\b(?:waiting for (?:a |an )?(?:free )?(?:go slot|resource slot|slot \(AIP_GO_SLOTS|cache lock)|resource.blocked|slot wait (?:timed out|timeout)|cache.lock.*timed out|index\.lock.*(?:exists|lock)|could not lock|database is locked)\b"),
    ("Stale source or Git state", r"\b(?:source (?:snapshot|tree|state).{0,90}(?:changed|drift)|stale (?:head|revision|evidence)|non-fast-forward|merge conflict|cannot rebase|would be overwritten)\b"),
    ("Timed out or interrupted", r"\b(?:command timed out|timed out after|deadline exceeded|context cancel[ls]?ed|process (?:was )?(?:killed|terminated)|command (?:was )?(?:aborted|interrupted))\b"),
    ("Tooling or environment", r"(?:command not found|No such file or directory|permission denied|not a git repository|unknown (?:flag|command)|unrecognized (?:option|argument)|unable to open database file|invalid worktree)"),
    ("Test or build failure", r"(?m)^(?:FAIL\b|--- FAIL:|panic:|# [\w./-]+\s*$)|\[build failed\]"),
    ("Provider or transport error", r"(?:rate.limit|too many requests|connection (?:refused|reset)|service unavailable|model not found|server error|gateway timeout)"),
]]
QUEUE = FAILURES[0][1]
READ = {"read", "grep", "glob", "list", "find", "ls", "search", "view_image"}
EDIT = {"patch", "apply_patch", "edit", "write", "replace", "multiedit"}
SHELL = {"bash", "shell", "exec_command", "terminal"}


def classify(name, args):
    name = str(name or "").lower().rsplit(".", 1)[-1]
    command = args.get("cmd", args.get("command", ""))
    if isinstance(command, list):
        command = command[-1] if command[:2] in (["/bin/bash", "-lc"], ["/bin/bash", "-c"],
                                                ["/bin/sh", "-c"], ["bash", "-lc"], ["bash", "-c"]) else " ".join(command)
    if name in SHELL or name == "execute" and command:
        command = str(command)
        control = command.split("\n", 1)[0] if "<<" in command else command
        if family := broad_family(control):
            return "Verification", family, command
        for category, family, pattern in COMMANDS:
            if pattern.search(control):
                return category, family, command
        return "Other tool", "Unclassified shell", command
    if name in EDIT:
        return "Editing", "File edit tool", ""
    if name == "skill" or name in READ and str(args.get("path", args.get("filePath", args.get("file", "")))).endswith(("AGENTS.md", "SKILL.md")):
        return "Exploration", "Workflow instructions", ""
    if "codegraph" in name:
        return "Exploration", "CodeGraph query", ""
    if name in READ:
        return "Exploration", "File and text tools", ""
    if "review" in name:
        return "Review", "Reviewer launch", ""
    if name == "subagent" and args.get("action") in {"wait", "status", "logs", "interrupt"}:
        family = "Subagent wait" if args["action"] == "wait" else "Subagent status and control"
        return "Wait and coordination", family, ""
    if name in {"subagent", "spawn_agent", "task", "agent", "followup_task", "send_message", "list_agents"}:
        return "Wait and coordination", "Agent coordination", ""
    if name in {"sleep", "wait", "wait_agent", "write_stdin", "question", "request_user_input", "request_user_input_async"}:
        return "Wait and coordination", "Harness wait or poll", ""
    if "web" in name or name in {"fetch_content", "get_search_content"}:
        return "Exploration", "Web research tools", ""
    return "Other tool", "Harness or extension tool", ""


@dataclass
class Span:
    start: float
    end: float
    category: str
    family: str = ""
    status: str = "unknown"
    failure: str = ""
    key: str = ""
    queued: bool = False
    priority: int = 20
    clock: str = "native"
    count: bool = True
    lead: bool = True


@dataclass
class Session:
    harness: str
    identity: str
    role: str
    origin: str
    spans: list = field(default_factory=list)
    workload: str = ""
    source_id: str = ""
    samples: dict = field(default_factory=lambda: defaultdict(list))
    windows: list = field(default_factory=list)
    breaks: list = field(default_factory=list)
    coverage: Counter = field(default_factory=Counter)

    def add(self, span):
        if span is None:
            self.coverage["untimed events"] += 1
        else:
            self.spans.append(span)


def span(start, end, category, **kwargs):
    if start is not None and end is not None and start <= end:
        return Span(start, end, category, **kwargs)
    return None


def tool(start, end, name, args, cwd, exit_code=None, status="unknown", output="", **kwargs):
    category, family, command = classify(name, args)
    output = output if isinstance(output, str) else json.dumps(output)
    if type(exit_code) is int:
        status = "ok" if exit_code == 0 else "error"
        if exit_code in (124, 130, 137, 143):
            status = "interrupted"
    if status == "error" or status == "interrupted":
        failure = next((name for name, pattern in FAILURES if pattern.search(output)),
                       "Unclassified nonzero/error")
        if status == "interrupted" and failure == "Unclassified nonzero/error":
            failure = "Timed out or interrupted"
    else:
        failure = ""
    status_output = output[:16000]
    key = digest(cwd, command.strip()) if command else ""
    if not key and family in {"CodeGraph query", "Workflow instructions", "File and text tools"}:
        key = digest(cwd, name, args)
    return span(start, end, category, family=family, status=status, failure=failure, key=key,
                queued=bool(QUEUE.search(status_output)), **kwargs)


def json_rows(stream, counters):
    for line in stream:
        try:
            row = json.loads(line)
            if isinstance(row, dict):
                yield row
            else:
                counters["invalid JSONL records"] += 1
        except ValueError:
            counters["invalid JSONL records"] += 1


def codex(rows, meta):
    cwd = meta["cwd"]
    source = meta.get("source")
    role = "child" if isinstance(source, dict) and "subagent" in source else "primary"
    origin = source if source in ("cli", "vscode", "exec") else "other" if role == "primary" else "subagent"
    session = Session("Codex", digest(meta.get("id"), meta.get("timestamp")), role, origin)
    session.source_id = digest("Codex", meta.get("id"))
    pending = {}
    turns = {}
    response_ids = set()
    wrappers = []
    shells = []
    last = None
    for row in rows:
        time = seconds(row.get("timestamp"))
        if time is None:
            continue
        last = max(last or time, time)
        item = object_value(row.get("payload"))
        kind = item.get("type")
        record = row.get("type")
        turn = item.get("root_turn_id") or item.get("turn_id")
        if record == "token_usage_record":
            response = row.get("response_id") or item.get("response_id")
            if response and response not in response_ids:
                response_ids.add(response)
                session.add(span(time, time, "Model exchange", family="Codex responses with usage",
                                 lead=False, clock="usage event"))
        elif record == "turn_context":
            cwd = item.get("cwd", cwd)
        elif record == "event_msg":
            if kind in {"task_started", "turn_started"}:
                turns[turn] = time
            elif kind in {"task_complete", "turn_complete", "turn_aborted"}:
                start = turns.pop(turn, None)
                elapsed = milliseconds(item.get("duration_ms"))
                if start is None and elapsed is not None:
                    start = time - elapsed
                    session.coverage["turns recovered from duration"] += 1
                if start is not None:
                    session.windows.append((start, time))
                else:
                    session.coverage["unpaired turn ends"] += 1
            elif kind in {"item_completed", "exec_command_end"}:
                event = object_value(item.get("item")) if kind == "item_completed" else item
                label = event.get("type") if kind == "item_completed" else "CommandExecution"
                end = seconds(item.get("completed_at_ms")) or time
                start = seconds(item.get("started_at_ms"))
                if label == "CommandExecution":
                    duration = object_value(event.get("duration"))
                    if duration and (start is None or start == end):
                        start = end - duration.get("secs", 0) - duration.get("nanos", 0) / 10**9
                    command = event.get("command")
                    legacy = pending.get(event.get("call_id"), ())
                    if not command and legacy:
                        command = legacy[2].get("cmd", legacy[2].get("command"))
                    result = tool(start, end, "exec_command", {"command": command or ""},
                                  event.get("cwd", cwd), event.get("exit_code"),
                                  output=event.get("aggregated_output", ""),
                                  priority=30, lead=False, clock="process")
                    if result:
                        shells.append(result)
                    else:
                        session.coverage["untimed shell commands"] += 1
                elif label == "ContextCompaction":
                    session.add(span(start, end, "Context compaction", priority=25))
            elif kind == "error":
                session.coverage["harness error events"] += 1
        elif record == "compacted":
            session.coverage["compaction records"] += 1
        elif record == "response_item":
            if kind in {"function_call", "custom_tool_call"} and item.get("call_id"):
                args = object_value(item.get("arguments", item.get("input")))
                pending[item["call_id"]] = (time, item.get("name", ""), args, cwd)
            elif kind in {"function_call_output", "custom_tool_call_output"}:
                call = pending.pop(item.get("call_id"), None)
                if not call:
                    continue
                start, name, args, call_cwd = call
                output = text_content(item.get("output"))
                if name in SHELL and shells and shells[-1].start <= time and shells[-1].end >= start:
                    wrappers.append(span(start, time, "Other tool", priority=10, count=False, clock="call envelope"))
                else:
                    wrappers.append(tool(start, time, name, args, call_cwd, output=output,
                                         priority=10, clock="call envelope"))
    session.coverage["unfinished tool calls"] += len(pending)
    for start in turns.values():
        later_turns = [begin for begin, _ in session.windows if begin >= start]
        stop = min(later_turns, default=last)
        if stop is not None and stop >= start:
            session.windows.append((start, stop))
            session.coverage["open turns clipped at next turn or last event"] += 1
    session.spans.extend(call for call in wrappers if call is not None)
    if wrappers:
        # Assign background runtime only where a tool call kept the agent waiting.
        # Keep the full process span for call and runtime diagnostics.
        waiting = union((call.start, call.end) for call in session.spans if call.clock == "call envelope")
        session.spans.extend(shells)
        for shell in shells:
            for start, end in overlaps(waiting, shell.start, shell.end):
                fields = vars(shell) | {"start": start, "end": end, "count": False, "lead": True}
                session.spans.append(Span(**fields))
    else:
        for shell in shells:
            shell.lead = True
            session.spans.append(shell)
    return session


def pi(rows, meta):
    cwd = meta["cwd"]
    role = "child" if meta.get("parentSession") or meta.get("parentSessionId") else "primary"
    session = Session("Pi", digest(meta.get("id"), meta.get("timestamp")), role, "jsonl")
    calls = {}
    for row in rows:
        message = object_value(row.get("message"))
        role = message.get("role")
        emitted = seconds(row.get("timestamp"))
        stamp = seconds(message.get("timestamp"))
        elapsed = milliseconds(message.get("durationMs"))
        if role == "user":
            if stamp is not None:
                session.breaks.append(stamp)
        elif role == "assistant":
            for entry in message.get("content", []):
                if isinstance(entry, dict) and entry.get("type") == "toolCall":
                    calls[entry.get("id")] = object_value(entry.get("arguments"))
            status = message.get("stopReason")
            is_error = status in {"error", "aborted"}
            end = stamp + elapsed if stamp is not None and elapsed is not None else emitted
            session.add(span(stamp, end, "Model exchange", status="error" if is_error else "ok",
                             failure="Model error or abort" if is_error else "", priority=10,
                             clock="duration" if elapsed is not None else "message envelope"))
            if status != "toolUse" and end is not None:
                session.breaks.append(end)
        elif role == "toolResult":
            name = message.get("toolName", "")
            args = calls.pop(message.get("toolCallId"), {})
            start = stamp - elapsed if stamp is not None and elapsed is not None else None
            output = text_content(message.get("content"))
            nested = object_value(message.get("nestedCalls")).get("calls") or []
            if not nested:
                nested = object_value(message.get("details")).get("calls") or []
            nested_spans = []
            if isinstance(nested, list) and start is not None:
                for entry in nested:
                    if not isinstance(entry, dict):
                        continue
                    duration = milliseconds(entry.get("durationMs"))
                    if duration is None:
                        session.coverage["untimed nested calls"] += 1
                        continue
                    nested_spans.append(tool(stamp - min(duration, elapsed), stamp,
                                             entry.get("name", ""), object_value(entry.get("arguments", entry.get("args"))),
                                             cwd, status={"ok": "ok", "error": "error", "cancelled": "interrupted"}.get(entry.get("status"), "unknown"),
                                             output=entry.get("error", ""), lead=False, clock="nested duration"))
            if len(nested_spans) == 1:
                child = nested_spans[0]
                session.add(Span(**(vars(child) | {"lead": True, "count": False, "priority": 30})))
                session.add(span(start, stamp, "Other tool", priority=10, count=False, clock="duration"))
            elif nested_spans:
                session.add(span(start, stamp, "Batch tool", priority=20, count=False, clock="duration"))
            else:
                session.add(tool(start, stamp, name, args, cwd, status="error" if message.get("isError") else "ok",
                                 output=output, clock="duration"))
            session.spans.extend(nested_spans)
        elif row.get("type") == "compaction":
            session.coverage["compaction records"] += 1
    return session


def opencode_tool(entry, cwd):
    state = object_value(entry.get("state"))
    times = object_value(entry.get("time"))
    old_times = object_value(state.get("time"))
    began = seconds(times.get("ran", old_times.get("start")))
    ended = seconds(times.get("completed", old_times.get("end")))
    args = object_value(state.get("input"))
    metadata = object_value(state.get("metadata"))
    status = {"completed": "ok", "error": "error"}.get(state.get("status"), "unknown")
    return tool(began, ended, entry.get("name", entry.get("tool", "")), args,
                   args.get("workdir", args.get("cwd", cwd)), metadata.get("exit", metadata.get("exitCode")),
                   status, state.get("error") or text_content(state.get("content", state.get("output"))))


def opencode(db, root, start, end, counters):
    tables = {row[0] for row in db.execute("SELECT name FROM sqlite_master WHERE type='table'")}
    current = {"session_v2", "session_message", "session_part"} <= tables
    if not current and not {"session", "message", "part"} <= tables:
        raise ValueError("unrecognized OpenCode SQLite schema")
    session_table, message_table, part_table = (
        ("session_v2", "session_message", "session_part") if current else ("session", "message", "part"))
    fork = "fork_session_id" if current else "NULL"
    sessions = db.execute(f"""SELECT id, directory, parent_id, {fork}, title
        FROM {session_table}
        WHERE (directory = ? OR substr(directory, 1, ?) = ?)
        AND time_created < ? AND time_updated >= ? ORDER BY time_created""",
                          (root, len(root) + 1, root + os.sep, end * 1000, start * 1000))
    message_type = "type" if current else "json_extract(data, '$.role')"
    message_order = "seq" if current else "time_created, id"
    part_filter = "type" if current else "json_extract(data, '$.type')"
    for sid, cwd, parent, forked, title in sessions:
        if forked:
            counters["OpenCode forks excluded"] += 1
            continue
        session = Session("OpenCode", digest(sid), "child" if parent else "primary",
                          "session_v2" if current else "legacy SQLite")
        if re.match(r"^kiro-review .+ \[[^\]]+\]$", title or "", re.I):
            session.workload = "Kiro review panel"
        query = f"""SELECT {message_type}, time_created, data FROM {message_table}
            WHERE session_id = ? AND {message_type} IN ('assistant', 'user', 'idle', 'compaction')
            ORDER BY {message_order}"""
        embedded = set()
        for kind, created, raw in db.execute(query, (sid,)):
            if kind in {"user", "idle"}:
                session.breaks.append(seconds(created))
                continue
            if kind == "compaction":
                session.coverage["compaction records"] += 1
                continue
            message = object_value(raw)
            for entry in message.get("content", []) or []:
                if isinstance(entry, dict) and entry.get("type") == "tool":
                    session.add(opencode_tool(entry, cwd))
                    if entry.get("id"):
                        embedded.add(entry["id"])
            times = object_value(message.get("time"))
            began = seconds(times.get("created", created))
            streamed = seconds(times.get("streamed"))
            completed = seconds(times.get("completed"))
            used_tools = message.get("finish") in {"tool-calls", "tool_use"}
            is_error = bool(message.get("error"))
            session.add(span(began, streamed or completed,
                             "Model exchange" if streamed is not None or not used_tools else "Assistant step",
                             status="error" if is_error else "ok",
                             failure="Model error or abort" if is_error else "", priority=10,
                             clock="streamed" if streamed is not None else "message envelope"))
            if not used_tools and completed is not None:
                session.breaks.append(completed)
        query = f"""SELECT data FROM {part_table} WHERE session_id = ? AND {part_filter} = 'tool'"""
        for (raw,) in db.execute(query, (sid,)):
            entry = object_value(raw)
            if entry.get("id") not in embedded:
                session.add(opencode_tool(entry, cwd))
        yield session


def union(intervals):
    merged = []
    for start, end in sorted(intervals):
        if end <= start:
            continue
        if merged and start <= merged[-1][1]:
            merged[-1] = (merged[-1][0], max(end, merged[-1][1]))
        else:
            merged.append((start, end))
    return merged


def overlaps(intervals, start, end):
    for left, right in intervals:
        if right > start and left < end:
            yield max(left, start), min(right, end)


def read_sessions(args, start, end, counters):
    seen = set()
    for harness, inputs, header, parser in (
        ("Codex", args.codex, "session_meta", codex), ("Pi", args.pi, "session", pi),
    ):
        for root in inputs:
            if not root.exists():
                counters[f"{harness} missing paths"] += 1
                continue
            candidates = root.rglob("*.jsonl") if root.is_dir() else [root]
            for path in sorted(candidates):
                if path.stat().st_mtime < start:
                    continue
                with path.open(encoding="utf-8", errors="replace") as stream:
                    rows = json_rows(stream, counters)
                    first = next(rows, {})
                    if first.get("type") != header:
                        counters[f"{harness} unrecognized headers"] += 1
                        continue
                    meta = first.get("payload", {}) if harness == "Codex" else first
                    if not within(meta.get("cwd"), args.repo):
                        continue
                    created = seconds(meta.get("timestamp"))
                    if created is not None and created >= end:
                        continue
                    identity = (harness, meta.get("id"))
                    if identity in seen and identity[1]:
                        counters[f"{harness} duplicate session files"] += 1
                        continue
                    seen.add(identity)
                    yield parser(rows, meta)
    for path in args.opencode:
        if not path.is_file():
            counters["OpenCode missing paths"] += 1
            continue
        if path.resolve() in seen:
            continue
        seen.add(path.resolve())
        with sqlite3.connect(path.resolve().as_uri() + "?mode=ro", uri=True) as db:
            db.execute("BEGIN")
            yield from opencode(db, args.repo, start, end, counters)
