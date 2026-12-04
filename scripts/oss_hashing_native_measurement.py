"""Fixed native-choice measurements of unmodified OSS test binaries."""
import json
import math
from pathlib import Path
import re

from oss_hashing_outer_measurement import (LIMIT, compiled_inputs, check_tests, digest, file_identity,
                                          hardware_identity, need, profile_breakdown, sha, source_identity,
                                          strict_json, timing_row, verify_profile_total)

PACKAGES = {'runtimebundle': 'internal/infra/runtimebundle', 'checkpoint': 'internal/core/metering/checkpoint'}
PROBE = 'TestMeteringDigestNativeChoice'
CHECKS = {
    'runtimebundle': {
        'TestCompileGeneration_MeteringDigestStaysProcessOwned',
        'TestCompileGeneration_MeteringDigestStaysProcessOwned/auto',
        'TestCompileGeneration_MeteringDigestStaysProcessOwned/sha256',
        'TestCompileGeneration_MeteringDigestStaysProcessOwned/sha512_256',
        'TestMeteringDigestBudget', 'TestMeteringDigestInconsistentSamples', 'TestMeteringDigestSelection',
        'TestMeteringDigestSelection/auto_marginal', 'TestMeteringDigestSelection/auto_slower',
        'TestMeteringDigestSelection/bad_measurement', 'TestMeteringDigestSelection/cancelled',
        'TestMeteringDigestSelection/default_clear_win', 'TestMeteringDigestSelection/explicit_alternate',
        'TestMeteringDigestSelection/explicit_stock', 'TestMeteringDigestSelection/invalid_mode',
    },
    'checkpoint': {
        'TestAlternateBillableDomain', 'TestAlternateBillableFixedLeaves', 'TestBillableFingerprint_V2Encoding',
        'TestOrderedBillableDomains', 'TestOrderedBillableDomains/sha256', 'TestOrderedBillableDomains/sha512_256',
        'TestSchemeBoundHolderAndPublicProjection',
        'TestSchemeBoundHolderAndPublicProjection/json', 'TestSchemeBoundHolderAndPublicProjection/yaml',
    },
}
CASES = {'structured': 'BenchmarkPrivateMeteringFreeze/ordered_custom/owned',
         'schemas': 'BenchmarkPrivateMeteringFreeze/legacy_schema_aggregate/owned'}
SCHEMES = ('SHA256', 'SHA512_256')
BENCH_SCHEMES = {'SHA256': 'sha256', 'SHA512_256': 'sha512_256'}
GO_ENV = {'GOVERSION': 'go1.26.11', 'GOOS': 'linux', 'GOARCH': 'amd64', 'GOAMD64': 'v1',
          'CGO_ENABLED': '0', 'GOFLAGS': '', 'GOEXPERIMENT': '', 'GOFIPS140': 'off', 'GOTOOLCHAIN': 'local'}
CONTROLS = {'suite': 'native-choice', 'go_version': '1.26.11', 'goos': 'linux', 'goarch': 'amd64',
            'cgo_enabled': 0, 'goamd64': 'v1', 'gomaxprocs': 2, 'gogc': 100, 'gomemlimit': 'off',
            'cpu': 2, 'count': 10, 'benchtime_ms': 1000, 'profile_benchtime_ms': 3000}
SOURCE_KEYS = ('source_revision_sha256', 'export_archive_sha256', 'source_tree_sha256')
DISPATCH_KEYS = ('cpu_sample_ns', 'sha256_shani_ns', 'sha256_generic_ns', 'sha256_avx2_ns')


def check_correctness(raw, expected):
    check_tests(raw, expected)
    need(set(re.findall(r'^=== RUN\s+(\S+)\s*$', raw, re.M)) == expected)


def probe_row(raw, trial):
    check_correctness(raw, {PROBE})
    marker = 'METERING_DIGEST_NATIVE'
    need(raw.count(marker) == 1)
    line = next(line.strip() for line in raw.splitlines() if marker in line)
    match = re.fullmatch(r'(?:[A-Za-z0-9_.-]+:[0-9]+: )?'+marker+r' choice=([01]) elapsed_ns=([0-9]{1,16})', line)
    need(match is not None)
    elapsed = int(match[2])
    need(0 < elapsed <= LIMIT)
    return {'trial': trial, 'choice': int(match[1]), 'elapsed_ns': elapsed}


def bounded_int(value, minimum=0):
    return type(value) is int and minimum <= value <= LIMIT


def validate_report(report):
    hashes = (*SOURCE_KEYS, 'recipe_sha256', 'toolchain_sha256', 'hardware_affinity_sha256')
    need(report.keys() == {*CONTROLS, *hashes, 'hardware', 'affinity_cpu_count', 'compiled_closure_sha256',
                           'binary_sha256', 'correctness', 'trials', 'rows', 'dispatch'})
    need(all(type(report[k]) is type(v) and report[k] == v for k, v in CONTROLS.items()))
    need(report['hardware'] in ('sha-ni', 'non-sha-ni') and bounded_int(report['affinity_cpu_count'], 1))
    identities = [report[k] for k in hashes]
    for key in ('compiled_closure_sha256', 'binary_sha256'):
        need(isinstance(report[key], dict) and report[key].keys() == PACKAGES.keys())
        identities.extend(report[key].values())
    need(all(type(h) is str and re.fullmatch(r'[0-9a-f]{64}', h) for h in identities))
    correctness = report['correctness']
    need(isinstance(correctness, dict) and correctness.keys() == CHECKS.keys())
    need(all(type(correctness[k]) is int and correctness[k] == len(tests) > 0 for k, tests in CHECKS.items()))

    trials = report['trials']
    need(isinstance(trials, list) and len(trials) == 10)
    for trial, row in enumerate(trials, 1):
        need(isinstance(row, dict) and row.keys() == {'trial', 'choice', 'elapsed_ns'})
        need(type(row['trial']) is int and row['trial'] == trial)
        need(type(row['choice']) is int and row['choice'] in (0, 1) and bounded_int(row['elapsed_ns'], 1))
    timings = report['rows']
    expected = [(c, v, p) for p in range(1, 11) for c in CASES for v in (SCHEMES if p%2 else SCHEMES[::-1])]
    need(isinstance(timings, list) and len(timings) == len(expected) == 40)
    for row, key in zip(timings, expected):
        need(isinstance(row, dict) and row.keys() == {'case', 'variant', 'pair', 'iterations', 'ns_op', 'bytes_op', 'allocs_op'})
        need(type(row['pair']) is int and (row['case'], row['variant'], row['pair']) == key)
        need(bounded_int(row['iterations'], 1) and type(row['ns_op']) in (int, float))
        need(0 < row['ns_op'] <= LIMIT and math.isfinite(row['ns_op']))
        need(bounded_int(row['bytes_op']) and bounded_int(row['allocs_op']))
    validate_dispatch(report['dispatch'], report['hardware'])


def validate_dispatch(profile, lane):
    need(isinstance(profile, dict) and profile.keys() == set(DISPATCH_KEYS))
    need(all(bounded_int(v) for v in profile.values()))
    shani = profile['sha256_shani_ns']
    other = profile['sha256_generic_ns'] + profile['sha256_avx2_ns']
    need(0 < shani + other <= profile['cpu_sample_ns'])
    need((shani > 0 and other == 0) if lane == 'sha-ni' else (lane == 'non-sha-ni' and other > 0 and shani == 0))


def make_report(source, recipe, toolchain, closures, binaries, hardware, lane, correctness, trials, timings, dispatch):
    return {**source, **CONTROLS, 'hardware': lane, 'hardware_affinity_sha256': digest(hardware),
            'affinity_cpu_count': len(hardware), 'recipe_sha256': recipe, 'toolchain_sha256': toolchain,
            'compiled_closure_sha256': closures, 'binary_sha256': binaries, 'correctness': correctness,
            'trials': trials, 'rows': timings, 'dispatch': dispatch}


def recipe_files():
    here = Path(__file__).resolve().parent
    return {name: here/name for name in ('oss_hashing_native_measurement.py', 'oss_hashing_outer_measurement.py',
                                        'oss_hashing_measurement.py')}


def measure_native(tree, archive, scratch, source_digest, output, env, run, lane='sha-ni'):
    work = scratch/'native-choice'
    work.mkdir(mode=0o700)
    need(not output.exists())
    recipe = recipe_files()
    recipe_id = file_identity(recipe)
    source = source_identity(tree, archive, source_digest)
    hardware = hardware_identity(lane)
    tmp, cache = work/'tmp', work/'go-cache'
    tmp.mkdir(mode=0o700); cache.mkdir(mode=0o700)
    env = dict(env, TMPDIR=str(tmp), GOCACHE=str(cache))

    def command(name, args, cwd=tree):
        need(hardware_identity(lane) == hardware)
        log = work/(name+'.log')
        need(not log.exists())
        run([str(arg) for arg in args], cwd, env, log)
        need(hardware_identity(lane) == hardware)
        return log.read_text(errors='replace')

    need(command('version', ['go', 'version']).strip() == 'go version go1.26.11 linux/amd64')
    env_keys = ('GOROOT', 'GOMODCACHE', 'GOCACHE', *GO_ENV, 'GOENV', 'GOWORK')
    goenv = strict_json(command('goenv', ['go', 'env', '-json', *env_keys]))
    need(isinstance(goenv, dict) and goenv.keys() == set(env_keys))
    need(all(goenv[k] == v for k, v in GO_ENV.items()))
    need(env['GOENV'] == 'off' and goenv['GOENV'] in ('', 'off') and goenv['GOWORK'] == 'off')
    need(goenv['GOCACHE'] == str(cache))
    goroot = Path(goenv['GOROOT'])
    tools = {'go': goroot/'bin/go', **{name: goroot/'pkg/tool/linux_amd64'/name for name in ('compile', 'asm', 'link', 'vet')}}
    compiler_id = file_identity(tools)
    pprof = work/'pprof'
    build_flags = ['-trimpath', '-mod=readonly']
    command('build-pprof', ['go', 'build', *build_flags, '-o', pprof, 'cmd/pprof'])
    need(file_identity(tools) == compiler_id)
    tools['pprof'] = pprof
    toolchain = file_identity(tools)
    manifests, paths, binaries = {}, {}, {}
    for alias, package in PACKAGES.items():
        raw = command('list-'+alias, ['go', 'list', *build_flags, '-deps', '-test', '-json', './'+package])
        manifests[alias], paths[alias] = compiled_inputs(tree, None, raw, goenv)
        need('testmain/github.com/aiproxer/aiproxer/'+package+'.test' in manifests[alias])
        binary = work/(alias+'.test')
        command('build-'+alias, ['go', 'test', *build_flags, '-c', '-o', binary, './'+package])
        binaries[alias] = sha(binary)
    (work/'compiled-inputs.json').write_text(json.dumps(manifests, sort_keys=True))
    (work/'binary-identities.json').write_text(json.dumps(binaries, sort_keys=True))

    def verify():
        need(hardware_identity(lane) == hardware and source_identity(tree, archive, source_digest) == source)
        need(file_identity(recipe_files()) == recipe_id and file_identity(tools) == toolchain)
        for alias in PACKAGES:
            raw = (work/('list-'+alias+'.log')).read_text(errors='replace')
            need(compiled_inputs(tree, None, raw, goenv) == (manifests[alias], paths[alias]))
            need(sha(work/(alias+'.test')) == binaries[alias])

    def binary_run(alias, name, *args):
        return command(name, [work/(alias+'.test'), '-test.cpu=2', '-test.timeout=15m', '-test.count=1', *args], work)

    def bench(name, case, scheme, pair, duration, *flags):
        selector = CASES[case]+'/'+BENCH_SCHEMES[scheme]
        selection = '/'.join('^'+segment+'$' for segment in selector.split('/'))
        raw = binary_run('checkpoint', name, '-test.run=^$', '-test.bench='+selection, '-test.benchmem',
                         '-test.benchtime='+duration, *flags)
        return {**timing_row(raw, selector, scheme, pair), 'case': case}

    verify()
    correctness = {}
    for alias, tests in CHECKS.items():
        selection = '^('+'|'.join(sorted({name.split('/')[0] for name in tests}))+')$'
        check_correctness(binary_run(alias, 'check-'+alias, '-test.run='+selection, '-test.v'), tests)
        correctness[alias] = len(tests)
    trials = [probe_row(binary_run('runtimebundle', f'choice-{trial:02d}', '-test.run=^'+PROBE+'$', '-test.v'), trial)
              for trial in range(1, 11)]
    prof = work/'native.pprof'
    bench('profile', 'structured', 'SHA256', 1, '3s', '-test.cpuprofile='+str(prof))
    binary = work/'checkpoint.test'
    profile = profile_breakdown(command('profile-raw', [pprof, '-raw', binary, prof]))
    verify_profile_total(command('profile-top', [pprof, '-top', '-cum', binary, prof]), profile)
    dispatch = {key: profile[key] for key in DISPATCH_KEYS}
    validate_dispatch(dispatch, lane)
    verify()
    timings = []
    for pair in range(1, 11):
        for case in CASES:
            for scheme in (SCHEMES if pair%2 else SCHEMES[::-1]):
                timings.append(bench(f'pair-{pair:02d}-{case}-{scheme}', case, scheme, pair, '1s'))
    verify()
    report = make_report(source, recipe_id, toolchain, {k: digest(v) for k, v in manifests.items()},
                         binaries, hardware, lane, correctness, trials, timings, dispatch)
    validate_report(report)
    sanitized = json.dumps(report, indent=2, allow_nan=False)+'\n'
    f = output.open('x')
    try:
        with f:
            f.write(sanitized)
    except OSError:
        output.unlink()
        raise
