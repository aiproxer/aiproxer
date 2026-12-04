"""Capture allowlisted timing fields from a Codex process over loopback OTLP."""

import argparse
import gzip
import io
import json
import math
import os
import subprocess
import threading
from collections import defaultdict
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from traces import digest, seconds, span

MAX_BODY = 4 * 1024 * 1024
EVENTS = {"request_sent", "stream_completed", "turn_first_token"}


def milliseconds(value):
    try:
        duration = float(value) / 1000
    except (TypeError, ValueError):
        return None
    return duration if math.isfinite(duration) and duration >= 0 else None


def timing_events(packet):
    for resource in packet.get("resourceLogs", []):
        for scope in resource.get("scopeLogs", []):
            for record in scope.get("logRecords", []):
                attrs = {item["key"]: next(iter(item.get("value", {}).values()), None)
                         for item in record.get("attributes", [])}
                name = attrs.get("event.name")
                identifier = attrs.get("conversation.id")
                if not isinstance(identifier, str) or not identifier:
                    continue
                try:
                    timestamp = int(record.get("timeUnixNano", 0)) / 10**9
                except (TypeError, ValueError):
                    continue
                timestamp = timestamp or seconds(attrs.get("event.timestamp"))
                if not timestamp:
                    continue
                sample = {"session": digest("Codex", identifier), "at": timestamp}
                duration = milliseconds(attrs.get("duration_ms"))
                if name == "codex.websocket_request" and attrs.get("success") in (True, "true") and duration is not None:
                    yield sample | {"kind": "request_sent", "start": timestamp - duration}
                elif name == "codex.sse_event" and attrs.get("event.kind") == "response.completed":
                    yield sample | {"kind": "stream_completed", "first_token": milliseconds(attrs.get("ttft_ms"))}
                elif name == "codex.turn_ttft" and duration is not None:
                    yield sample | {"kind": "turn_first_token", "duration": duration}


def read_timing(paths, diagnostics):
    by_session = defaultdict(list)
    for path in paths:
        with path.open(encoding="utf-8") as file:
            for line in file:
                try:
                    sample = json.loads(line)
                    if sample["kind"] not in EVENTS or not isinstance(sample["session"], str):
                        raise ValueError("invalid timing event")
                    if not math.isfinite(sample["at"]) or any(
                            sample.get(key) is not None and (not math.isfinite(sample[key]) or sample[key] < 0)
                            for key in ("start", "duration", "first_token")):
                        raise ValueError("invalid timing value")
                    by_session[sample["session"]].append(sample)
                except (KeyError, TypeError, ValueError):
                    diagnostics["invalid Codex timing records"] += 1
    return by_session


def attach_to_session(session, samples, lower, upper):
    """Match unambiguous send/completion pairs within one recorded turn."""
    pending = None
    ambiguous = False
    for sample in sorted(samples, key=lambda row: row["at"]):
        stamp = sample["at"]
        kind = sample["kind"]
        if kind == "turn_first_token":
            if lower <= stamp < upper and (value := sample.get("duration")) is not None:
                session.samples["Turn to first token"].append(value)
            continue
        if kind == "request_sent":
            ambiguous = pending is not None
            pending = sample
            continue
        if lower <= stamp < upper and (value := sample.get("first_token")) is not None:
            session.samples["Stream to first token"].append(value)
        start = pending.get("start") if pending else None
        if start is not None and not ambiguous and sum(
                left <= start < stamp <= right for left, right in session.windows) == 1:
            session.add(span(start, stamp, "Model exchange", priority=5, clock="Codex OTLP"))
        elif lower <= stamp < upper:
            session.coverage["Codex streams without an unambiguous request"] += 1
        pending = None
        ambiguous = False


def capture(path, command):
    fd = os.open(path, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as destination:
        lock = threading.Lock()

        class Receiver(BaseHTTPRequestHandler):
            def do_POST(self):
                try:
                    size = int(self.headers.get("Content-Length", "0"))
                    if self.path != "/v1/logs" or not 0 < size <= MAX_BODY:
                        raise ValueError("invalid request")
                    data = self.rfile.read(size)
                    if self.headers.get("Content-Encoding") == "gzip":
                        with gzip.GzipFile(fileobj=io.BytesIO(data)) as compressed:
                            data = compressed.read(MAX_BODY + 1)
                    if len(data) > MAX_BODY:
                        raise ValueError("request too large")
                    rows = list(timing_events(json.loads(data)))
                except (OSError, KeyError, TypeError, ValueError):
                    self.send_error(400)
                    return
                with lock:
                    for row in rows:
                        destination.write(json.dumps(row) + "\n")
                    destination.flush()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(b"{}")

            def log_message(self, *_):
                pass

        with ThreadingHTTPServer(("127.0.0.1", 0), Receiver) as server:
            listener = threading.Thread(target=server.serve_forever, daemon=True)
            listener.start()
            endpoint = f"http://127.0.0.1:{server.server_port}/v1/logs"
            args = ["codex", "-c", f'otel.exporter={{otlp-http={{endpoint="{endpoint}", protocol="json"}}}}',
                    "-c", "otel.log_user_prompt=false", "-c", "otel.log_agent_responses=false"]
            try:
                status = subprocess.call([*args, *command])
                return status if status >= 0 else 128 - status
            except KeyboardInterrupt:
                return 130
            finally:
                server.shutdown()
                listener.join()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", required=True, type=Path, help="new local timing JSONL")
    parser.add_argument("command", nargs=argparse.REMAINDER, help="arguments passed to codex after --")
    args = parser.parse_args()
    command = args.command[1:] if args.command[:1] == ["--"] else args.command
    return capture(args.out, command)


if __name__ == "__main__":
    raise SystemExit(main())
