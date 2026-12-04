#!/usr/bin/env python3
import argparse
from collections import Counter
import hashlib
import json
import math
import os
from pathlib import Path
import platform
import re
import shutil
import subprocess


# Public aliases are part of the sample identity (Chat and Anthropic share a name).
SUITE = (
    ("canonicaljson", "internal/canonicaljson", True, (
        "BenchmarkBaseline2410_SumCall/64KiB", "BenchmarkBaseline2410_SumCall/1MiB")),
    ("compactionfacts", "internal/compactionfacts", True, (
        "BenchmarkBaseline2410_ReadFactsFromCall/64KiB", "BenchmarkBaseline2410_ReadFactsFromCall/1MiB")),
    ("checkpoint", "internal/core/metering/checkpoint", True, (
        "BenchmarkBaseline2410_FreezeBillable/64KiB", "BenchmarkBaseline2410_FreezeBillable/1MiB")),
    ("streamjson", "internal/plugins/backends/protocols/streamjson", True, (
        "BenchmarkPrepare1MiB/inline", "BenchmarkPrepare1MiB/spilled",
        "BenchmarkBaseline2410_PrepareInline/64KiB", "BenchmarkBaseline2410_PrepareInline/1MiB")),
    ("runtime", "internal/core/runtime", True, (
        "BenchmarkPreviewClampFourIterations/64KiB", "BenchmarkPreviewClampFourIterations/1024KiB",
        "BenchmarkBaseline2410_SeamItemDigests/64KiB", "BenchmarkBaseline2410_SeamItemDigests/1MiB")),
    ("source", "internal/plugins/features/compactioncontinuity/source", True, (
        "BenchmarkPrepareWatermark2413", "BenchmarkBaseline2410_DigestItems/64KiB",
        "BenchmarkBaseline2410_DigestItems/1MiB")),
    ("detector", "internal/infra/compactiondetect", False, (
        "BenchmarkRequestFacts2413/before", "BenchmarkRequestFacts2413/after")),
    ("chat", "internal/plugins/frontends/openailegacy", False, (
        "BenchmarkBuildEncodeOpts/size=65536", "BenchmarkBuildEncodeOpts/size=1048576")),
    ("anthropic", "internal/plugins/frontends/anthropic", False, (
        "BenchmarkBuildEncodeOpts/size=65536", "BenchmarkBuildEncodeOpts/size=1048576")),
    ("acp", "connector-support/acp", True, (
        "BenchmarkBaseline2410_HistoryAndToken/hashMessagesPrefix/64KiB",
        "BenchmarkBaseline2410_HistoryAndToken/stableCallToken/64KiB",
        "BenchmarkBaseline2410_HistoryAndToken/hashMessagesPrefix/1MiB",
        "BenchmarkBaseline2410_HistoryAndToken/stableCallToken/1MiB")),
)
COUNT = 6
FIXTURES = Path(__file__).resolve().parent / "oss-hashing-fixtures"
NUMBER = r"[0-9]{1,20}(?:\.[0-9]{1,20})?"
ROW = re.compile(
    rf"(\S+)\s+([0-9]{{1,20}})\s+({NUMBER}) ns/op\s+"
    rf"(?:({NUMBER}) MB/s\s+)?([0-9]{{1,20}}) B/op\s+([0-9]{{1,20}}) allocs/op"
)


class MeasurementError(Exception):
    pass


def require_sha_ni(cpuinfo):
    flags = [line.partition(":")[2].split() for line in cpuinfo.splitlines()
             if line.partition(":")[0].strip() == "flags"]
    required = {"sha_ni", "avx", "sse4_1", "ssse3"}
    if (platform.system() != "Linux" or platform.machine() != "x86_64" or
            not flags or any(not required.issubset(cpu) for cpu in flags)):
        raise MeasurementError("Linux amd64 SHA-NI and Go SIMD prerequisites are required.")


def sanitize(alias, cases, raw):
    expected = {case + "-2" for case in cases}
    counts = Counter()
    rows = []
    for line in raw.splitlines():
        line = line.strip()
        if not line.startswith("Benchmark"):
            continue
        match = ROW.fullmatch(line)
        if not match or match[1] not in expected:
            raise MeasurementError("Unexpected benchmark row.")
        name, iterations, ns, rate, allocated, allocations = match.groups()
        if int(iterations) <= 0 or float(ns) <= 0 or not math.isfinite(float(ns)):
            raise MeasurementError("Invalid benchmark sample.")
        counts[name] += 1
        row = {"case": f"{alias}::{name}", "iterations": int(iterations),
               "ns/op": float(ns), "B/op": int(allocated), "allocs/op": int(allocations)}
        if rate is not None:
            row["MB/s"] = float(rate)
        rows.append(row)
    if counts != Counter({name: COUNT for name in expected}):
        raise MeasurementError("Incomplete or extra benchmark samples.")
    return rows


def run(args, cwd, env, log):
    with log.open("wb") as output:
        completed = subprocess.run(args, cwd=cwd, env=env, stdout=output, stderr=subprocess.STDOUT)
    if completed.returncode != 0:
        raise MeasurementError("Measurement command failed.")


def measure(tree, archive, scratch, source_digest, output, suite="request-path", hardware="sha-ni", prepare_only=False):
    if suite not in ("request-path", "outer-sha2", "native-choice"):
        raise MeasurementError("Unknown hashing suite.")
    if suite == "native-choice" and prepare_only:
        raise MeasurementError("Unsupported native-choice controls.")
    if suite == "request-path":
        if hardware != "sha-ni" or prepare_only:
            raise MeasurementError("Unsupported request-path controls.")
        require_sha_ni(Path("/proc/cpuinfo").read_text())
    if not re.fullmatch(r"[0-9a-f]{64}", source_digest):
        raise MeasurementError("Invalid source identity.")
    env = os.environ.copy()
    for key in ("GODEBUG", "GOEXPERIMENT"):
        env.pop(key, None)
    env.update(CGO_ENABLED="0", GOOS="linux", GOARCH="amd64", GOAMD64="v1",
               GOMAXPROCS="2", GOGC="100", GOMEMLIMIT="off", GOTOOLCHAIN="local",
               GOENV="off", GOFLAGS="", GOWORK="off")
    if suite in ("outer-sha2", "native-choice"):
        env.pop("GOFIPS140", None)
    if suite == "native-choice":
        from oss_hashing_native_measurement import measure_native
        measure_native(tree, archive, scratch, source_digest, output, env, run, lane=hardware)
        return
    version = scratch / "version.log"
    run(["go", "version"], tree, env, version)
    if version.read_text().strip() != "go version go1.26.11 linux/amd64":
        raise MeasurementError("Go 1.26.11 linux/amd64 is required.")
    if suite == "outer-sha2":
        from oss_hashing_outer_measurement import measure_outer
        measure_outer(tree, archive, scratch, source_digest, output, env, run,
                      lane=hardware, prepare_only=prepare_only)
        return
    replacements = {}
    for alias, package, extra, _ in SUITE:
        if extra:
            fixture = scratch / f"{alias}_test.go"
            shutil.copyfile(FIXTURES / f"{alias}.gotmpl", fixture)
            replacements[str(tree / package / "zz_bench2410_test.go")] = str(fixture)
    overlay = scratch / "overlay.json"
    overlay.write_text(json.dumps({"Replace": replacements}))

    for alias, package, _, _ in SUITE:
        cwd, target = (tree / package, ".") if alias == "acp" else (tree, f"./{package}")
        run(["go", "test", f"-overlay={overlay}", "-c", "-o", str(scratch / f"{alias}.test"), target],
            cwd, env, scratch / f"{alias}.compile.log")

    rows = []
    for alias, _, _, cases in SUITE:
        names = sorted({case.split("/", 1)[0] for case in cases})
        selection = "^(" + "|".join(names) + ")$"
        log = scratch / f"{alias}.bench.log"
        run([str(scratch / f"{alias}.test"), "-test.run=^$", "-test.benchmem",
             f"-test.count={COUNT}", "-test.benchtime=500ms", "-test.cpu=2", f"-test.bench={selection}"],
            scratch, env, log)
        rows.extend(sanitize(alias, cases, log.read_text(errors="replace")))

    with archive.open("rb") as source:
        archive_digest = hashlib.file_digest(source, "sha256").hexdigest()
    report = {"source_revision_sha256": source_digest, "export_archive_sha256": archive_digest,
              "sha_ni": True, "go_version": "1.26.11", "goos": "linux", "goarch": "amd64",
              "cgo_enabled": 0, "goamd64": "v1", "gomaxprocs": 2, "gogc": 100,
              "gomemlimit": "off", "cpu": 2,
              "count": COUNT, "benchtime_ms": 500, "rows": rows}
    with output.open("x") as result:
        json.dump(report, result, indent=2, allow_nan=False)
        result.write("\n")


def main():
    parser = argparse.ArgumentParser(description="Measure hashing on a deterministic OSS export.")
    parser.add_argument("--tree", required=True, type=Path)
    parser.add_argument("--archive", required=True, type=Path)
    parser.add_argument("--scratch", required=True, type=Path)
    parser.add_argument("--source-digest", required=True)
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--suite", choices=("request-path", "outer-sha2", "native-choice"), default="request-path")
    parser.add_argument("--hardware", choices=("sha-ni", "non-sha-ni"), default="sha-ni")
    parser.add_argument("--prepare-only", action="store_true", help="Run outer gates without paired timings or artifact.")
    args = parser.parse_args()
    try:
        measure(args.tree.resolve(), args.archive.resolve(), args.scratch.resolve(),
                args.source_digest, args.output.resolve(), suite=args.suite,
                hardware=args.hardware, prepare_only=args.prepare_only)
    except Exception:
        # Raw subprocess output and paths stay in scratch, never in the public log.
        if args.suite in ("outer-sha2", "native-choice"):
            import traceback
            diagnostic = "outer-error.log" if args.suite == "outer-sha2" else "native-choice/error.log"
            try:
                (args.scratch / diagnostic).write_text(traceback.format_exc())
            except OSError:
                pass
        parser.exit(1, "Hashing measurement failed. Check SHA-NI, toolchain and suite in a private workspace.\n")


if __name__ == "__main__":
    main()
