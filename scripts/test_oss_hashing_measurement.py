import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import textwrap
import unittest
from unittest.mock import patch

import oss_hashing_measurement as measure


def sample_rows(cases):
    return "private diagnostic\n" + "".join(
        f"{case}-2   100  2.50 ns/op  5.0 MB/s  8 B/op  1 allocs/op\n"
        for case in cases for _ in range(6)
    )


class MeasurementTests(unittest.TestCase):
    def test_cpu_gate(self):
        with patch.object(measure.platform, "system", return_value="Linux"), \
             patch.object(measure.platform, "machine", return_value="x86_64"):
            features = ("sha_ni", "avx", "sse4_1", "ssse3")
            complete = "flags : " + " ".join(features) + "\n"
            measure.require_sha_ni(complete + complete)
            missing_features = tuple("flags : " + " ".join(f for f in features if f != missing) + "\n"
                                     for missing in features)
            for cpuinfo in ("flags : sha_ni_fake\n", "", complete + "flags : sse2\n",
                            *missing_features):
                with self.assertRaises(measure.MeasurementError):
                    measure.require_sha_ni(cpuinfo)
        with patch.object(measure.platform, "machine", return_value="aarch64"):
            with self.assertRaises(measure.MeasurementError):
                measure.require_sha_ni("flags : sha_ni\n")

    def test_sanitizer_exact_rows(self):
        cases = ("BenchmarkA", "BenchmarkB/sub")
        raw = sample_rows(cases)
        rows = measure.sanitize("chat", cases, raw)
        self.assertEqual(12, len(rows))
        self.assertEqual("chat::BenchmarkA-2", rows[0]["case"])
        self.assertEqual(2.5, rows[0]["ns/op"])
        self.assertNotIn("private diagnostic", json.dumps(rows))
        for invalid in (raw.replace("BenchmarkA-2", "BenchmarkUnknown-2", 1),
                        raw.split("\n", 2)[2], raw + raw.splitlines()[1] + "\n",
                        raw.replace("ns/op", "private metric", 1),
                        raw.replace("2.50", "NaN", 1),
                        raw.replace("-2", "-4", 1), "private diagnostic"):
            with self.subTest(invalid=invalid[:50]), self.assertRaises(measure.MeasurementError):
                measure.sanitize("chat", cases, invalid)

    def test_driver(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            tree = root / "tree"
            tree.mkdir()
            (tree / "connector-support/acp").mkdir(parents=True)
            for _, package, _, _ in measure.SUITE:
                (tree / package).mkdir(parents=True, exist_ok=True)
            archive = root / "export.tar"
            archive.write_bytes(b"synthetic archive")
            scratch = root / "scratch"
            scratch.mkdir()
            output = root / "measurement.json"
            with patch.object(measure, "require_sha_ni", side_effect=measure.MeasurementError):
                with self.assertRaises(measure.MeasurementError):
                    measure.measure(tree, archive, scratch, "a" * 64, output)
                self.assertFalse(output.exists())

            calls = []

            def fake_run(args, cwd, env, log):
                calls.append((args, cwd))
                self.assertEqual("0", env["CGO_ENABLED"])
                self.assertEqual("v1", env["GOAMD64"])
                self.assertEqual("2", env["GOMAXPROCS"])
                self.assertEqual("100", env["GOGC"])
                self.assertEqual("off", env["GOMEMLIMIT"])
                self.assertNotIn("GODEBUG", env)
                if args == ["go", "version"]:
                    log.write_text("go version go1.26.11 linux/amd64\n")
                elif args[:2] == ["go", "test"]:
                    overlay = json.loads((scratch / "overlay.json").read_text())
                    self.assertEqual(7, len(overlay["Replace"]))
                    self.assertTrue(all(Path(p).is_file() for p in overlay["Replace"].values()))
                    log.write_text("private compile output")
                else:
                    self.assertIn("-test.count=6", args)
                    self.assertIn("-test.benchtime=500ms", args)
                    self.assertIn("-test.cpu=2", args)
                    alias = Path(args[0]).stem
                    cases = next(c for a, _, _, c in measure.SUITE if a == alias)
                    log.write_text(sample_rows(cases))

            def fail_compile(args, cwd, env, log):
                if args[:2] == ["go", "test"]:
                    raise measure.MeasurementError("compile failed")
                fake_run(args, cwd, env, log)

            with patch.object(measure, "require_sha_ni"), patch.object(measure, "run", side_effect=fail_compile):
                with self.assertRaises(measure.MeasurementError):
                    measure.measure(tree, archive, scratch, "a" * 64, output)
                self.assertFalse(output.exists())
            calls.clear()
            with patch.object(measure, "require_sha_ni"), patch.object(measure, "run", side_effect=fake_run):
                measure.measure(tree, archive, scratch, "a" * 64, output)
            result = json.loads(output.read_text())
            self.assertEqual(162, len(result["rows"]))
            self.assertEqual(27, len({row["case"] for row in result["rows"]}))
            self.assertEqual(21, len(calls))
            self.assertNotIn("private", output.read_text())

    def test_source_selection(self):
        workflow = Path(__file__).resolve().parents[1] / ".github/workflows/oss-export-daily.yml"
        step = workflow.read_text().split("id: source\n", 1)[1].split("\n      - name:", 1)[0]
        script = textwrap.dedent(step.split("run: |\n", 1)[1])
        revision = "a" * 40
        key = "daily-oss-export-v1-" + hashlib.sha256(revision.encode()).hexdigest()
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            bin_dir = root / "bin"
            bin_dir.mkdir()
            git = bin_dir / "git"
            git.write_text('''#!/bin/bash
printf 'git %s\\n' "$*" >> "$CALLS"
case "$*" in
  ls-remote*) printf '%s\\trefs/heads/main\\n' "$FAKE_REVISION" ;;
  *rev-parse*) printf '%s\\n' "$FAKE_REVISION" ;;
esac
''')
            gh = bin_dir / "gh"
            gh.write_text('''#!/bin/bash
printf 'gh\\n' >> "$CALLS"
printf '%s\\n' "$FAKE_CACHES"
''')
            git.chmod(0o700)
            gh.chmod(0o700)
            env = dict(os.environ, PATH=f'{bin_dir}:{os.environ["PATH"]}',
                       ENTERPRISE_READ_TOKEN="synthetic", RUNNER_TEMP=temp,
                       GITHUB_REPOSITORY="aiproxer/aiproxer", GITHUB_REF="refs/heads/main",
                       GITHUB_OUTPUT=str(root / "output"), GITHUB_STEP_SUMMARY=str(root / "summary"),
                       CALLS=str(root / "calls"), FAKE_REVISION=revision)
            for mode, pin, cache_hit, success, fetch in (
                    ("", "", True, True, False), ("false", "", False, True, True),
                    ("true", revision.upper(), True, True, True), ("true", "", True, True, True),
                    ("true", "b" * 40, True, False, False), ("true", "not-a-revision", True, False, False)):
                with self.subTest(mode=mode, pin=pin, cache_hit=cache_hit):
                    for name in ("calls", "output", "summary"):
                        (root / name).write_text("")
                    env.update(MEASURE_HASHING=mode, SOURCE_REVISION=pin,
                               FAKE_CACHES=json.dumps({"actions_caches": [{"key": key}] if cache_hit else []}))
                    result = subprocess.run(["bash", "-c", script], env=env, capture_output=True, text=True)
                    self.assertEqual(success, result.returncode == 0)
                    calls = (root / "calls").read_text()
                    self.assertEqual(fetch, "fetch --quiet" in calls)
                    self.assertEqual(mode != "true", "gh\n" in calls)
                    output = (root / "output").read_text()
                    self.assertEqual(fetch, f"cache_key={key}" in output)
                    self.assertNotIn(revision, result.stdout + result.stderr + output)

    def test_failed_command_is_not_success(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            log = root / "raw.log"
            with self.assertRaises(measure.MeasurementError):
                measure.run(["sh", "-c", "echo private compile failure; exit 1"], root, os.environ.copy(), log)
            self.assertIn("private compile failure", log.read_text())


if __name__ == "__main__":
    unittest.main()
