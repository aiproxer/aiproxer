#!/usr/bin/env python3
"""Measure local agent workflows and write aggregate timing evidence."""

import argparse
import csv
import json
import math
import os
import shutil
import sqlite3
import statistics
import subprocess
from collections import Counter, defaultdict
from datetime import datetime, timezone
from pathlib import Path

from codex_timing import attach_to_session, read_timing
from traces import BROAD_CHECKS, overlaps, read_sessions, union


LABELS = {
    "Model exchange": "#2563eb", "Assistant step": "#475569", "Unattributed turn time": "#475569",
    "Verification": "#b45309", "Commit gate": "#b45309", "Exploration": "#0f766e",
    "Wait and coordination": "#be123c", "Delivery": "#7e22ce", "Review": "#7e22ce",
    "Editing": "#15803d", "Workflow administration": "#475569", "Setup and indexing": "#475569",
    "Other tool": "#64748b", "Batch tool": "#64748b", "Parallel tools": "#64748b",
    "Context compaction": "#64748b",
}
HARNESSES = ("Codex", "Pi", "OpenCode")
REPEATABLE = {"Verification", "Exploration"}


def iso(value):
    return datetime.fromtimestamp(value, timezone.utc).isoformat(timespec="seconds")


def duration(value):
    if value >= 3600:
        return f"{value / 3600:.2f} h"
    if value >= 60:
        return f"{value / 60:.1f} min"
    return f"{value:.2f} s"


def cutoff(value):
    try:
        # Dates and zone-less inputs are interpreted as UTC.
        stamp = datetime.fromisoformat(value.replace("Z", "+00:00"))
        return stamp.replace(tzinfo=stamp.tzinfo or timezone.utc).timestamp()
    except ValueError as error:
        raise argparse.ArgumentTypeError("use an ISO-8601 date or datetime") from error


def activity_windows(session, gap):
    spans = union((item.start, item.end) for item in session.spans if item.lead)
    if session.harness == "Codex" and session.windows:
        # Keep recorded turns, plus separately observed activity outside them.
        return union([*session.windows, *spans])
    if not spans:
        return []
    breaks = sorted(set(session.breaks))
    joined = [spans[0]]
    index = 0
    for start, end in spans[1:]:
        left, right = joined[-1]
        while index < len(breaks) and breaks[index] < right:
            index += 1
        boundary = index < len(breaks) and breaks[index] <= start
        if start - right <= gap and not boundary:
            joined[-1] = (left, end)
        else:
            joined.append((start, end))
    return joined


def timeline(session, windows, lower, upper):
    """Sweep half-open spans; parallel calls never inflate session time."""
    default = "Unattributed turn time" if session.harness == "Codex" else "Between recorded events"
    events = defaultdict(list)
    for start, end in overlaps(windows, lower, upper):
        events[start].append((0, default, 1))
        events[end].append((0, default, -1))
    for item in session.spans:
        if not item.lead:
            continue
        start, end = max(item.start, lower), min(item.end, upper)
        if start < end:
            events[start].append((item.priority, item.category, 1))
            events[end].append((item.priority, item.category, -1))
    active = Counter()
    last = None
    runs = []
    for stamp, changes in sorted(events.items()):
        if last is not None and (0, default) in active and stamp > last:
            priority = max(p for p, _ in active)
            categories = {c for p, c in active if p == priority}
            category = next(iter(categories)) if len(categories) == 1 else "Parallel tools"
            if runs and runs[-1][2] == category and runs[-1][1] == last:
                runs[-1] = (runs[-1][0], stamp, category)
            else:
                runs.append((last, stamp, category))
        for priority, category, delta in changes:
            key = priority, category
            active[key] += delta
            if not active[key]:
                del active[key]
        last = stamp
    return runs


def count_calls(session, lower, upper):
    families = defaultdict(Counter)
    failures = defaultdict(Counter)
    longest = []
    seen = set()
    for item in sorted(session.spans, key=lambda span: (span.start, span.end)):
        if not item.count:
            continue
        counted = lower <= item.start < upper
        elapsed = max(0, min(upper, item.end) - max(lower, item.start))
        if item.category in {"Editing", "Commit gate", "Delivery", "Setup and indexing"}:
            seen.clear()
        if not counted and not elapsed:
            continue
        family = item.family or item.category
        stats = families[family]
        stats["calls"] += counted
        stats["recorded_seconds"] += elapsed
        if elapsed >= 300 and item.family:
            longest.append({
                "family": family, "seconds": elapsed, "start_utc": iso(item.start),
                "status": item.status, "failure": item.failure, "clock": item.clock,
            })
        if item.failure:
            fail = failures[item.failure]
            fail["calls"] += counted
            fail["recorded_seconds"] += elapsed
            stats["errors"] += counted
        if item.queued:
            stats["queue_markers"] += counted
        if item.key and item.category in REPEATABLE:
            if item.key in seen:
                stats["repeat_calls"] += counted
                stats["repeat_seconds"] += elapsed
                stats["repeat_verification_seconds"] += elapsed if item.category == "Verification" else 0
            if item.status == "ok":
                seen.add(item.key)
    return families, failures, sorted(longest, key=lambda x: -x["seconds"])[:10]


def merge_stats(dest, source):
    for name, stats in source.items():
        dest[name].update(stats)


def add_transitions(edges, runs, omit=None):
    before = "Start"
    previous_end = None
    for start, end, category in runs:
        if start != previous_end and before != "Start":
            edges[before, "End"]["count"] += 1
            before = "Start"
        previous_end = end
        if category == omit:
            continue
        edge = edges[before, category]
        edge["count"] += 1
        edge["seconds"] += end - start
        before = category
    if before != "Start":
        edges[before, "End"]["count"] += 1


class Summary:
    def __init__(self):
        self.categories = Counter()
        self.transitions = defaultdict(Counter)
        self.graph_transitions = defaultdict(Counter)
        self.windows = []
        self.families = defaultdict(Counter)
        self.failures = defaultdict(Counter)
        self.coverage = Counter()
        self.sessions = []
        self.samples = defaultdict(list)

    def add(self, session, runs, calls, failures, longest):
        if not runs and not calls:
            return
        categories = Counter()
        for start, end, category in runs:
            categories[category] += end - start
            self.windows.append((start, end))
        add_transitions(self.transitions, runs)
        add_transitions(self.graph_transitions, runs, omit="Between recorded events")
        self.categories.update(categories)
        self.coverage.update(session.coverage)
        for name, samples in session.samples.items():
            self.samples[name].extend(samples)
        merge_stats(self.families, calls)
        merge_stats(self.failures, failures)
        distinct = union((a, b) for a, b, _ in runs)
        self.sessions.append({
            "harness": session.harness, "role": session.role, "origin": session.origin,
            "session": session.identity, "first_utc": iso(runs[0][0]) if runs else "",
            "workload": session.workload, "longest_calls": longest,
            "active_seconds": sum(categories.values()), "activity_blocks": len(distinct),
            "categories": dict(categories), "families": {k: dict(v) for k, v in calls.items()},
            "failures": {k: dict(v) for k, v in failures.items()},
        })

    def metrics(self):
        times = [s["active_seconds"] for s in self.sessions if s["active_seconds"]]
        active = sum(self.categories.values())
        return {
            "sessions": len(self.sessions), "timed_sessions": len(times), "active_seconds": active,
            "covered_wall_seconds": sum(b - a for a, b in union(self.windows)),
            "median_session_seconds": statistics.median(times) if times else 0,
            "roles": dict(Counter(s["role"] for s in self.sessions)),
            "origins": dict(Counter(s["origin"] for s in self.sessions)),
            "timing_samples": {
                name: {"samples": len(samples), "median_seconds": statistics.median(samples),
                       "p90_seconds": sorted(samples)[math.ceil(len(samples) * 0.9) - 1]}
                for name, samples in self.samples.items()
            },
            "workloads": {
                name: {"sessions": sum(s["workload"] == name for s in self.sessions),
                       "active_seconds": sum(s["active_seconds"] for s in self.sessions if s["workload"] == name)}
                for name in sorted({s["workload"] for s in self.sessions if s["workload"]})
            },
            "categories": dict(self.categories.most_common()),
            "broad_verification": {
                "calls": sum(self.families[k]["calls"] for k in BROAD_CHECKS if k in self.families),
                "recorded_seconds": sum(self.families[k]["recorded_seconds"] for k in BROAD_CHECKS if k in self.families),
            },
            "families": {k: dict(v) for k, v in self.families.items()},
            "failures": {k: dict(v) for k, v in self.failures.items()},
            "coverage": dict(self.coverage),
            "transitions": [{"from": a, "to": b, **v} for (a, b), v in sorted(self.transitions.items())],
            "graph_transitions": [{"from": a, "to": b, **v} for (a, b), v in sorted(self.graph_transitions.items())],
        }


def write_graph(path, summary, title, max_edges):
    """Write a transition graph where an edge times the destination runs."""
    ranked = sorted(summary.graph_transitions.items(), key=lambda pair: pair[1]["seconds"], reverse=True)
    visible = {edge for edge, _ in ranked[:max_edges]}
    visible |= {edge for edge, stats in ranked if "End" in edge and stats["count"] and
                any(edge[0] == to for _, to in visible)}
    omitted = len(ranked) - len(visible)
    nodes = set().union(*visible) if visible else set()
    line = ["digraph workflow {", '  rankdir=LR;', '  bgcolor="white";',
            '  graph [fontname="sans-serif", labelloc=t, fontsize=14];',
            '  node [shape=box, style=rounded, fontname="sans-serif", fontsize=11];',
            '  edge [fontname="sans-serif", fontsize=9, color="#64748b"];',
            f'  label={json.dumps(title + chr(10) + f"Top {max_edges} timed transitions, {omitted} edges omitted. Edge labels time the destination.", ensure_ascii=False)};']
    for node in sorted(nodes):
        detail = f"\n{duration(summary.categories[node])}" if node in summary.categories else ""
        line.append(f'  {json.dumps(node)} [label={json.dumps(node + detail)}, color="{LABELS.get(node, "#64748b")}"];')
    for edge, stat in ranked:
        if edge not in visible:
            continue
        a, b = map(json.dumps, edge)
        label = f"{stat['count']:,} ×" + (f" / {duration(stat['seconds'])}" if stat["seconds"] else "")
        line.append(f'  {a} -> {b} [label={json.dumps(label, ensure_ascii=False)}];')
    line.append("}")
    path.write_text("\n".join(line) + "\n", encoding="utf-8")
    if shutil.which("dot") and nodes:
        subprocess.run(["dot", "-Tsvg", str(path), "-o", str(path.with_suffix(".svg"))], check=True)


def table(header, rows):
    return ["| " + " | ".join(header) + " |", "| " + " | ".join("---" for _ in header) + " |",
            *("| " + " | ".join(str(cell) for cell in row) + " |" for row in rows), ""]


def markdown(start, end, metrics, coverage):
    all_metrics = metrics["All"]
    lines = ["# Agent workflow timing", "", f"{iso(start)} to {iso(end)} (UTC, end exclusive).", "",
             "Session activity sums overlapping sessions. Covered wall time unions their activity intervals. "
             "Pi and OpenCode activity uses recorded model and tool intervals with bounded internal gaps. "
             "Codex includes recorded turn boundaries. These totals describe the captured workload.", ""]
    lines += table(
        ("Harness", "Sessions", "Primary", "Child", "Session activity", "Covered wall", "Median timed session"),
        [(name, m["sessions"], m["roles"].get("primary", 0), m["roles"].get("child", 0),
          duration(m["active_seconds"]), duration(m["covered_wall_seconds"]), duration(m["median_session_seconds"]))
         for name, m in metrics.items()])
    lines += ["## Foreground time", ""]
    lines += table(("Category", *metrics), [
        (category, *(duration(m["categories"].get(category, 0)) for m in metrics.values()))
        for category in all_metrics["categories"]])
    if samples := all_metrics["timing_samples"]:
        lines += ["## Codex first-token timing", ""]
        lines += table(("Client signal", "Samples", "Median", "p90"), [
            (name, s["samples"], duration(s["median_seconds"]), duration(s["p90_seconds"]))
            for name, s in samples.items()])
    lines += ["## Broad local verification", "",
              "Counts match recognized shell invocations such as full local CI, whole-module checks, "
              "all-module lint, and repository-wide parity. Compare matching worktree scopes or time windows. "
              "A series of checks assembled across commands or workers requires evidence review.", ""]
    lines += table(("Harness", "Calls started", "Recorded call time"), [
        (name, m["broad_verification"]["calls"], duration(m["broad_verification"]["recorded_seconds"]))
        for name, m in metrics.items()])
    lines += ["## Tool activity", "",
              "Recorded durations can overlap and include background work. Repeats match an earlier successful "
              "invocation since the last visible mutation or delivery/setup command in the session. "
              "External edits, changed output, and shell side effects can invalidate the comparison.", ""]
    columns = ("Family", "Calls", "Recorded", "Errors", "Queue markers", "Repeat calls", "Repeat time")
    rows = []
    for family, s in sorted(all_metrics["families"].items(), key=lambda p: p[1]["recorded_seconds"], reverse=True):
        rows.append((family, s["calls"], duration(s["recorded_seconds"]), s.get("errors", 0),
                     s.get("queue_markers", 0), s.get("repeat_calls", 0), duration(s.get("repeat_seconds", 0))))
    lines += table(columns, rows)
    lines += ["## Error evidence", "",
              "Each row attributes elapsed time within the failing invocation. Follow-up investigation and retries "
              "may add time. Output matching is heuristic and only uses retained output.", ""]
    lines += table(("Recorded signal", "Calls", "Recorded"), [
        (family, s["calls"], duration(s["recorded_seconds"]))
        for family, s in sorted(all_metrics["failures"].items(), key=lambda p: p[1]["recorded_seconds"], reverse=True)])
    graph_extension = "svg" if shutil.which("dot") else "dot"
    lines += ["## Workflow graphs", "", *(
        f"- [{harness} transitions]({harness.lower()}.{graph_extension})" for harness in HARNESSES if metrics[harness]["timed_sessions"]),
        "", "## Coverage", ""]
    lines += table(("Input or timing issue", "Count"), [
        *sorted((key, value) for key, value in coverage.items() if value),
        *sorted((key, value) for key, value in all_metrics["coverage"].items() if value)])
    return "\n".join(lines)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    home = Path.home()
    parser.add_argument("--repo", required=True, help="absolute project container or checkout path")
    parser.add_argument("--since", required=True, type=cutoff)
    parser.add_argument("--until", type=cutoff, default=datetime.now(timezone.utc).timestamp())
    parser.add_argument("--out", required=True, type=Path, help="new directory for aggregate evidence")
    parser.add_argument("--codex", type=Path, action="append", help="rollout JSONL file or directory, repeatable")
    parser.add_argument("--codex-timing", type=Path, action="append", default=[], help="allowlisted Codex OTLP timing JSONL")
    parser.add_argument("--pi", type=Path, action="append", help="session JSONL file or directory, repeatable")
    parser.add_argument("--opencode", type=Path, action="append", help="SQLite database, repeatable")
    parser.add_argument("--gap-seconds", type=float, default=30, help="maximum inferred gap inside Pi/OpenCode chains")
    parser.add_argument("--graph-edges", type=int, default=13, help="maximum ranked transitions per graph")
    args = parser.parse_args(argv)
    if args.until <= args.since or not 0 <= args.gap_seconds < float("inf") or args.graph_edges < 1:
        parser.error("require an increasing date range, a finite nonnegative gap, and a positive edge count")
    if not Path(args.repo).is_absolute():
        parser.error("--repo must be absolute")
    args.repo = os.path.normpath(args.repo)
    codex_root = Path(os.environ.get("CODEX_HOME", home / ".codex"))
    app = Path(os.environ.get("XDG_DATA_HOME", home / ".local/share"))
    args.codex = args.codex or [codex_root / "sessions", codex_root / "archived_sessions"]
    args.pi = args.pi or [home / ".pi/agent/sessions"]
    args.opencode = args.opencode or [app / "opencode/opencode.db"]

    names = ("All", *HARNESSES)
    summaries = {name: Summary() for name in names}
    primary = {name: Summary() for name in names}
    daily = defaultdict(Counter)
    counters = Counter()
    try:
        captured = read_timing(args.codex_timing, counters)
        for session in read_sessions(args, args.since, args.until, counters):
            if session.harness == "Codex" and session.source_id in captured:
                attach_to_session(session, captured.pop(session.source_id), args.since, args.until)
            windows = activity_windows(session, args.gap_seconds)
            runs = timeline(session, windows, args.since, args.until)
            calls, failures, longest = count_calls(session, args.since, args.until)
            for name in ("All", session.harness):
                summaries[name].add(session, runs, calls, failures, longest)
                if session.role == "primary":
                    primary[name].add(session, runs, calls, failures, longest)
            for start, end, category in runs:
                while start < end:
                    day = int(start // 86400)
                    stop = min(end, (day + 1) * 86400)
                    key = (iso(day * 86400)[:10], session.harness, session.role)
                    daily[key][category] += stop - start
                    start = stop
    except (OSError, sqlite3.Error, ValueError) as error:
        parser.exit(1, f"Could not read the configured traces ({type(error).__name__}). Check paths and input schemas.\n")
    if captured:
        counters["Codex timing sessions without a matched rollout"] = len(captured)
    if not summaries["All"].sessions:
        parser.exit(1, f"No matching project activity in the requested interval. Input diagnostics {dict(counters)}\n")
    args.out.mkdir(mode=0o700, parents=True, exist_ok=False)
    metrics = {name: summary.metrics() for name, summary in summaries.items()}
    document = {
        "since_utc": iso(args.since), "until_utc": iso(args.until), "gap_seconds": args.gap_seconds,
        "inputs": dict(counters), "totals": metrics,
        "primary_only": {name: summary.metrics() for name, summary in primary.items()},
        "sessions": summaries["All"].sessions,
    }
    (args.out / "metrics.json").write_text(json.dumps(document, indent=2) + "\n", encoding="utf-8")
    with (args.out / "daily.csv").open("w", newline="", encoding="utf-8") as file:
        writer = csv.writer(file)
        writer.writerow(("day_utc", "harness", "role", "category", "session_seconds"))
        for (day, harness, role), categories in sorted(daily.items()):
            for name, elapsed in sorted(categories.items()):
                writer.writerow((day, harness, role, name, round(elapsed, 6)))
    for harness in HARNESSES:
        write_graph(args.out / f"{harness.lower()}.dot", summaries[harness],
                    f"{harness} workflow • {duration(metrics[harness]['active_seconds'])} of session activity", args.graph_edges)
    (args.out / "report.md").write_text(markdown(args.since, args.until, metrics, counters), encoding="utf-8")
    print(f"{metrics['All']['sessions']:,} sessions, {duration(metrics['All']['active_seconds'])} of captured activity")
    print(args.out / "report.md")


if __name__ == "__main__":
    main()
