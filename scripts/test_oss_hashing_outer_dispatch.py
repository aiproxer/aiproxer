import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import types
import unittest
from unittest.mock import patch

import oss_hashing_measurement as measure


class OuterDispatchTests(unittest.TestCase):
    def test_workflow_opt_in_preserves_default_and_boundary(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/oss-export-daily.yml").read_text()
        self.assertIn("hashing_suite:", workflow)
        self.assertIn("default: request-path", workflow)
        self.assertIn("--suite \"$HASHING_SUITE\"", workflow)
        self.assertIn("github.ref == 'refs/heads/main'", workflow)
        self.assertIn("environment: oss-export-source", workflow)
        self.assertNotIn("pull_request_target", workflow)

    def test_outer_dispatch_does_not_run_legacy_suite(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            archive = root / "export.tar"
            archive.write_bytes(b"synthetic export")
            output = root / "result.json"
            called = []

            def fake_run(args, cwd, env, log):
                self.assertEqual(["go", "version"], args)
                log.write_text("go version go1.26.11 linux/amd64\n")

            def fake_outer(tree, source, scratch, identity, result, env, runner, lane, prepare_only):
                self.assertEqual(root, tree)
                self.assertEqual(archive, source)
                self.assertEqual("a" * 64, identity)
                self.assertEqual("2", env["GOMAXPROCS"])
                self.assertEqual("off", env["GOMEMLIMIT"])
                self.assertIs(fake_run, runner)
                self.assertEqual('non-sha-ni', lane)
                self.assertTrue(prepare_only)
                called.append("outer")
                result.write_text(json.dumps({"outer": True}))

            module = types.SimpleNamespace(measure_outer=fake_outer)
            with patch.object(measure, "require_sha_ni"), patch.object(measure, "run", fake_run), \
                    patch.dict("sys.modules", {"oss_hashing_outer_measurement": module}):
                measure.measure(root, archive, root, "a" * 64, output, suite="outer-sha2",
                                hardware="non-sha-ni", prepare_only=True)
            self.assertEqual(["outer"], called)
            self.assertEqual({"outer": True}, json.loads(output.read_text()))

    def test_cli_failure_keeps_subprocess_diagnostic_private(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            go = root/'go'
            go.write_text('#!/bin/sh\necho SECRET_SENTINEL\nexit 7\n')
            go.chmod(0o700)
            proc = subprocess.run([sys.executable, str(Path(measure.__file__)), '--tree', str(root),
                                   '--archive', str(root/'source.tar'), '--scratch', str(root),
                                   '--source-digest', 'a'*64, '--output', str(root/'result.json'),
                                   '--suite', 'outer-sha2'], env=dict(os.environ, PATH=str(root)+':'+os.environ['PATH']),
                                  capture_output=True, text=True)
            self.assertNotEqual(proc.returncode, 0)
            self.assertNotIn('SECRET_SENTINEL', proc.stdout+proc.stderr)
            self.assertNotIn(str(root), proc.stdout+proc.stderr)
            self.assertFalse((root/'result.json').exists())
            self.assertIn('SECRET_SENTINEL', (root/'version.log').read_text())

    def test_unknown_suite_rejected(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            with self.assertRaises((ValueError, measure.MeasurementError)):
                measure.measure(root, root / "archive", root, "a" * 64, root / "result", suite="../../private")


if __name__ == "__main__":
    unittest.main()
