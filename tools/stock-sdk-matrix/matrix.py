"""Exercise a spawned aipstd with official SDKs and loopback upstream fixtures."""

import contextlib
import http.client
import http.server
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time

from fixtures import model_inventory, stream_fixture
from scenarios import LEGACY_THINKING_MODEL, SCENARIOS, applies, expect, scenario

FRONTENDS = {"chat": "openai-legacy", "responses": "openai-responses", "anthropic": "anthropic"}
BACKENDS = {
    "chat": ("openai-legacy", "gpt-4o-mini", "/v1/chat/completions"),
    "responses": ("openai-responses", "gpt-4o-mini", "/v1/responses"),
    "anthropic": ("anthropic", "claude-3-5-haiku-20241022", "/v1/messages"),
    "gemini": ("gemini", "gemini-2.0-flash", "/v1beta/models/gemini-2.0-flash:streamGenerateContent?alt=sse"),
}
HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
TIMEOUT = 20
CLIENT_KEY = "sdk-matrix-dummy-key"


class Capture(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def do_GET(self):
        path, body = model_inventory(self.server.protocol, self.server.models)
        if self.path.split("?", 1)[0] != path:
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps(body).encode())

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.server.requests.append((self.path, body, self.headers.get("anthropic-version")))
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        self.wfile.write(self.server.fixture)


@contextlib.contextmanager
def upstream(protocol):
    with http.server.HTTPServer(("127.0.0.1", 0), Capture) as server:
        server.requests = []
        server.protocol = protocol
        _, server.model, _ = BACKENDS[protocol]
        server.models = [server.model]
        if protocol == "anthropic":
            server.models.append(LEGACY_THINKING_MODEL)
        server.fixture = stream_fixture(protocol, server.model)
        worker = threading.Thread(target=server.serve_forever)
        worker.start()
        try:
            yield server
        finally:
            server.shutdown()
            worker.join()


def child_env(scratch):
    env = {key: os.environ[key] for key in ("PATH", "SYSTEMROOT") if key in os.environ}
    env.update(HOME=str(scratch), XDG_CONFIG_HOME=str(scratch), XDG_DATA_HOME=str(scratch))
    return env


def wait_until_ready(process, port):
    deadline = time.monotonic() + TIMEOUT
    while process.poll() is None and time.monotonic() < deadline:
        connection = http.client.HTTPConnection("127.0.0.1", port, timeout=1)
        try:
            connection.request("GET", "/healthz", headers={"Authorization": f"Bearer {CLIENT_KEY}"})
            if connection.getresponse().status == 200:
                return
        except OSError:
            pass
        finally:
            connection.close()
        time.sleep(0.05)
    raise RuntimeError("aipstd did not become ready")


@contextlib.contextmanager
def proxy(binary, protocol, server, fallback_protocol, fallback, scratch, env):
    with socket.socket() as reservation:
        reservation.bind(("127.0.0.1", 0))
        port = reservation.getsockname()[1]

    def backend_config(wire_protocol, endpoint):
        backend, _, _ = BACKENDS[wire_protocol]
        base_url = f"http://127.0.0.1:{endpoint.server_port}"
        if wire_protocol in ("chat", "responses"):
            base_url += "/v1"
        return {"id": backend, "enabled": True, "config": {"base_url": base_url}}

    fallback_backend, fallback_model, _ = BACKENDS[fallback_protocol]
    config = {
        "server": {"address": f"127.0.0.1:{port}"},
        "access": {"mode": "single_user"},
        "auth": {
            "event_delivery": "disabled",
            "handler": "local_api_key",
            "required_level": "api_key",
            "local_api_keys": [{
                "key_id": "matrix", "principal_id": "matrix", "key": CLIENT_KEY,
                "attribution": {"tenant_id": "matrix"},
            }],
        },
        "routing": {"max_attempts": 1, "default_route": f"{fallback_backend}:{fallback_model}"},
        "continuity": {"store": "memory", "in_memory": True},
        "diagnostics": {"enabled": True},
        "plugins": {
            "frontends": [{"id": kind, "enabled": True} for kind in FRONTENDS.values()],
            "backends": [backend_config(protocol, server), backend_config(fallback_protocol, fallback)],
        },
    }
    config_path = scratch / "proxy.json"
    config_path.write_text(json.dumps(config))
    proxy_env = env | {
        key: "sdk-matrix-upstream-dummy-key"
        for key in ("ANTHROPIC_API_KEY", "GEMINI_API_KEY", "OPENAI_API_KEY")
    }
    with tempfile.TemporaryFile() as log:
        process = subprocess.Popen(
            [binary, "serve", "--config", config_path],
            cwd=scratch, env=proxy_env, stdout=log, stderr=log,
        )
        try:
            wait_until_ready(process, port)
            yield f"http://127.0.0.1:{port}"
        except Exception:
            log.seek(0)
            print(log.read().decode(errors="replace"), file=sys.stderr)
            raise
        finally:
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()


def run_cell(name, protocol, frontend, runtime, command, origin, backend, model, path, server, fallback, env):
    label = f"{runtime}/{frontend}->{protocol}/{name}"
    before = len(server.requests)
    fallback_before = len(fallback.requests)

    def request(mode, body, fixture, *, anthropic_version=None):
        start = len(server.requests)
        server.fixture = fixture or b""
        args = [*command, frontend, origin, mode, json.dumps(body)]
        if anthropic_version is not None:
            args.append(anthropic_version)
        result = subprocess.run(
            args,
            env=env, capture_output=True, text=True, timeout=TIMEOUT,
        )
        if result.returncode != 0:
            raise RuntimeError(result.stderr.strip())
        captures = server.requests[start:]
        if len(fallback.requests) != fallback_before:
            raise AssertionError(f"request reached default {fallback.protocol}:{fallback.model}")
        if fixture is None:
            expect(len(captures), 0)
            return json.loads(result.stdout), None
        expect(len(captures), 1)
        actual_path, captured, api_version = captures[0]
        if name == "anthropic-controls":
            expect(api_version, "2023-06-01")
        expect(actual_path, path)
        if protocol != "gemini":
            expect(captured["model"], model)
            expect(captured["stream"], True)
        return json.loads(result.stdout), captured

    try:
        selector = model if name == "bare-model" else f"{backend}:{model}"
        scenario(name, frontend, protocol, selector, model, runtime, request)
    except (AssertionError, KeyError, IndexError, TypeError, ValueError, RuntimeError, subprocess.TimeoutExpired) as err:
        print(f"FAIL {label}: {err}", file=sys.stderr, flush=True)
        for capture in server.requests[before:]:
            print(f"  captured: {capture!r}", file=sys.stderr, flush=True)
        for capture in fallback.requests[fallback_before:]:
            print(f"  fallback capture: {capture!r}", file=sys.stderr, flush=True)
        return False
    print(f"PASS {label}", flush=True)
    return True


def run_matrix(binary, ts_client, scenarios=SCENARIOS):
    commands = {"python": [sys.executable, HERE / "client.py"], "typescript": ["node", ts_client]}
    results = {name: [] for name in scenarios}
    for protocol, (backend, native_model, path) in BACKENDS.items():
        with tempfile.TemporaryDirectory(prefix="aip-sdk-") as tmp:
            scratch = Path(tmp)
            env = child_env(scratch)
            fallback_protocol = "chat" if protocol == "anthropic" else "anthropic"
            with upstream(protocol) as server, upstream(fallback_protocol) as fallback:
                with proxy(binary, protocol, server, fallback_protocol, fallback, scratch, env) as origin:
                    for name, checks in results.items():
                        model = LEGACY_THINKING_MODEL if name == "anthropic-controls" else native_model
                        for frontend in FRONTENDS:
                            if not applies(name, frontend, protocol):
                                continue
                            for runtime, command in commands.items():
                                checks.append(run_cell(
                                    name, protocol, frontend, runtime, command, origin,
                                    backend, model, path, server, fallback, env,
                                ))
    for name, checks in results.items():
        print(f"{name}: {sum(checks)}/{len(checks)} passed")
    print(f"Stock SDK matrix: {sum(sum(checks) for checks in results.values())}/"
          f"{sum(len(checks) for checks in results.values())} passed")
    return 0 if all(checks and all(checks) for checks in results.values()) else 1


def main():
    with tempfile.TemporaryDirectory(prefix="aip-stock-sdk-matrix-") as tmp:
        scratch = Path(tmp)
        binary = scratch / ("aipstd.exe" if os.name == "nt" else "aipstd")
        for name in ("package.json", "package-lock.json", "client.ts"):
            shutil.copyfile(HERE / name, scratch / name)
        subprocess.run(
            ["npm", "ci", "--ignore-scripts", "--no-audit", "--no-fund"],
            cwd=scratch, check=True,
        )
        subprocess.run(
            ["go", "build", "-o", binary, "./cmd/aipstd"],
            cwd=ROOT, env=os.environ | {"GOWORK": "off"}, check=True,
        )
        return run_matrix(binary, scratch / "client.ts")


if __name__ == "__main__":
    sys.exit(main())
