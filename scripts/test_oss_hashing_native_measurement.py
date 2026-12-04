import copy
import hashlib
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch

import oss_hashing_measurement as entry
from oss_hashing_measurement import MeasurementError
import oss_hashing_native_measurement as native


def passed(names):
    return ''.join(f'=== RUN   {name}\n--- PASS: {name} (0.00s)\n' for name in names) + 'PASS\n'


def benchmark(case):
    return f'{case}-2 123 2.5 ns/op 12 B/op 3 allocs/op\nPASS\n'


class NativeTests(unittest.TestCase):
    def test_probe_marker_exact_and_unexpected_choice_is_data(self):
        valid = passed([native.PROBE]) + '    probe_test.go:42: METERING_DIGEST_NATIVE choice=1 elapsed_ns=100\n'
        self.assertEqual(native.probe_row(valid, 1), {'trial': 1, 'choice': 1, 'elapsed_ns': 100})
        for raw in (passed([native.PROBE]), valid + valid, valid.replace('choice=1', 'choice=2'),
                    valid.replace('choice=1', 'choice=true'), valid.replace('100', '0'),
                    valid.replace('100', str(2**53)), valid.replace('100', 'NaN'),
                    valid.replace('100', '100 extra=SECRET'), valid.replace('--- PASS:', '--- SKIP:'),
                    valid.replace(native.PROBE, 'TestSECRET'), valid + 'METERING_DIGEST_NATIVE malformed\n'):
            with self.subTest(raw=raw), self.assertRaises(MeasurementError):
                native.probe_row(raw, 1)
        self.assertEqual(native.probe_row('SECRET\n'+valid.replace('choice=1', 'choice=0'), 1)['choice'], 0)

    def test_required_correctness_subtests(self):
        expected = {'TestA', 'TestA/required'}
        native.check_correctness(passed(expected), expected)
        for raw in ('PASS\n', passed(['TestA']), passed(expected | {'TestA/extra'}),
                    passed(expected).replace('--- PASS: TestA/required', '--- SKIP: TestA/required')):
            with self.assertRaises(MeasurementError):
                native.check_correctness(raw, expected)

    def test_report_schema(self):
        report = native.make_report(dict.fromkeys(native.SOURCE_KEYS, 'a'*64), 'b'*64, 'c'*64,
                                    dict.fromkeys(native.PACKAGES, 'd'*64), dict.fromkeys(native.PACKAGES, 'e'*64),
                                    {0: ['sha_ni']}, 'sha-ni', {k: len(v) for k, v in native.CHECKS.items()},
                                    [{'trial': t, 'choice': 1, 'elapsed_ns': 1} for t in range(1, 11)],
                                    [{'case': c, 'variant': v, 'pair': p, 'iterations': 1, 'ns_op': 2.5,
                                      'bytes_op': 0, 'allocs_op': 0} for p in range(1, 11)
                                     for c in native.CASES for v in (native.SCHEMES if p%2 else native.SCHEMES[::-1])],
                                    {'cpu_sample_ns': 10, 'sha256_shani_ns': 10, 'sha256_generic_ns': 0, 'sha256_avx2_ns': 0})
        native.validate_report(report)
        edits = [lambda r: r.update(secret='SECRET'), lambda r: r.update(recipe_sha256='SECRET'),
                 lambda r: r.update(cpu=True), lambda r: r['compiled_closure_sha256'].update(secret='a'*64),
                 lambda r: r['correctness'].update(checkpoint=0), lambda r: r['trials'].pop(),
                 lambda r: r['trials'][0].update(trial=True), lambda r: r['trials'][0].update(choice=True),
                 lambda r: r['trials'][0].update(trial=2), lambda r: r['trials'][0].update(choice=2),
                 lambda r: r['trials'][0].update(elapsed_ns=2**53), lambda r: r['trials'][0].update(raw='SECRET'),
                 lambda r: r['rows'].pop(), lambda r: r['rows'][0].update(case='SECRET'),
                 lambda r: r['rows'][0].update(variant='SECRET'), lambda r: r['rows'][0].update(pair=0),
                 lambda r: r['rows'][0].update(pair=True), lambda r: r['rows'][0].update(ns_op=float('nan')),
                 lambda r: r['rows'][0].update(ns_op=float('inf')), lambda r: r['rows'][0].update(iterations=True),
                 lambda r: r['rows'][0].update(allocs_op=-1), lambda r: r['rows'][0].update(extra='SECRET'),
                 lambda r: r['rows'].__setitem__(0, r['rows'][1]), lambda r: r['dispatch'].update(sha256_avx2_ns=1),
                 lambda r: r['dispatch'].update(sha256_shani_ns=0), lambda r: r['dispatch'].update(cpu_sample_ns=True),
                 lambda r: r['dispatch'].update(cpu_sample_ns=9), lambda r: r['dispatch'].update(secret='SECRET'),
                 lambda r: r.update(hardware='non-sha-ni')]
        for i, edit in enumerate(edits):
            broken = copy.deepcopy(report)
            edit(broken)
            with self.subTest(i=i), self.assertRaises(MeasurementError):
                native.validate_report(broken)
        report['hardware'] = 'non-sha-ni'
        report['dispatch'].update(sha256_shani_ns=0, sha256_generic_ns=2, sha256_avx2_ns=8)
        native.validate_report(report)

    def test_dispatch_is_opt_in_and_normalizes_environment(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with patch.dict(os.environ, {'GODEBUG': 'cpu.all=off', 'GOEXPERIMENT': 'secret', 'GOFIPS140': 'on'}), \
                    patch.object(entry, 'require_sha_ni') as legacy, patch.object(native, 'measure_native') as run:
                entry.measure(root, root/'archive', root, 'a'*64, root/'output', suite='native-choice', hardware='non-sha-ni')
                run.assert_called_once()
                legacy.assert_not_called()
                env = run.call_args.args[5]
                self.assertEqual(env['GOMAXPROCS'], '2')
                self.assertEqual(env['GOWORK'], 'off')
                for key in ('GODEBUG', 'GOEXPERIMENT', 'GOFIPS140'):
                    self.assertNotIn(key, env)
                self.assertEqual(run.call_args.kwargs['lane'], 'non-sha-ni')
                with self.assertRaises(MeasurementError):
                    entry.measure(root, root/'archive', root, 'a'*64, root/'output', suite='native-choice', prepare_only=True)
                run.assert_called_once()
        workflow = (Path(__file__).resolve().parents[1]/'.github/workflows/oss-export-daily.yml').read_text()
        self.assertIn('          - native-choice\n        default: request-path', workflow)
        self.assertIn('default: false', workflow)
        self.assertIn('if: steps.source.outputs.cache_key != \'\' && !inputs.measure_hashing', workflow)

    def test_cli_failure_has_no_artifact_or_private_diagnostic(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            proc = subprocess.run([sys.executable, str(Path(entry.__file__)), '--tree', str(root),
                                   '--archive', str(root/'SECRET'), '--scratch', str(root),
                                   '--source-digest', 'a'*64, '--output', str(root/'result.json'),
                                   '--suite', 'native-choice'], capture_output=True, text=True)
            self.assertNotEqual(proc.returncode, 0)
            self.assertNotIn('SECRET', proc.stdout+proc.stderr)
            self.assertNotIn(str(root), proc.stdout+proc.stderr)
            self.assertFalse((root/'result.json').exists())

    def test_run_uses_fixed_unmodified_binaries_and_rejects_drift(self):
        for drift in (None, 'archive', 'source', 'header', 'new-header', 'testmain', 'binary', 'tool', 'recipe',
                      'hardware', 'missing-probe', 'wrong-dispatch', 'bad-timing', 'duplicate-goenv',
                      'compile-failure', 'skipped-correctness'):
            with self.subTest(drift=drift), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                tree = root/'tree'; tree.mkdir()
                for name in ('go.mod', 'go.sum', 'test.go'):
                    (tree/name).write_text(name)
                archive = root/'export.tar'
                revision = 'a'*40
                with tarfile.open(archive, 'w', pax_headers={'comment': revision}) as tar:
                    for path in tree.iterdir():
                        data = path.read_bytes(); member = tarfile.TarInfo(path.name); member.size = len(data); member.mode = 0o644
                        tar.addfile(member, io.BytesIO(data))
                goroot = root/'stdlib'
                header = goroot/'pkg/include/textflag.h'
                header.parent.mkdir(parents=True)
                header.touch(); (header.parent/'funcdata.h').touch()
                for name in ('bin/go', 'pkg/tool/linux_amd64/compile', 'pkg/tool/linux_amd64/asm',
                             'pkg/tool/linux_amd64/link', 'pkg/tool/linux_amd64/vet'):
                    path = goroot/name; path.parent.mkdir(parents=True, exist_ok=True); path.touch()
                recipe = root/'recipe'; recipe.touch()
                output = root/'result.json'
                binaries, generated, benches, probes = {}, {}, [], []
                hardware = {0: ['sha_ni']}

                def fake_run(args, cwd, env, log):
                    self.assertFalse(any(arg.startswith('-overlay') for arg in args))
                    self.assertEqual('0', env['CGO_ENABLED'])
                    cache = Path(env['GOCACHE']); cache.mkdir(exist_ok=True)
                    text = 'SECRET\n'
                    if args[:2] == ['go', 'version']:
                        text = 'go version go1.26.11 linux/amd64\n'
                    elif args[:2] == ['go', 'env']:
                        text = json.dumps({**native.GO_ENV, 'GOENV': 'off', 'GOWORK': 'off', 'GOROOT': str(goroot),
                                           'GOMODCACHE': str(root/'modules'), 'GOCACHE': str(cache)})
                        if drift == 'duplicate-goenv':
                            text = text[:-1]+',"GOFLAGS":""}'
                    elif args[:2] == ['go', 'build']:
                        Path(args[args.index('-o')+1]).touch()
                    elif args[:2] == ['go', 'list']:
                        self.assertEqual(['-trimpath', '-mod=readonly', '-deps', '-test', '-json'], args[2:-1])
                        package = args[-1][2:]
                        key = 'github.com/aiproxer/aiproxer/'+package+'.test'
                        path = cache/Path(package).name; path.write_text('testmain'); generated[package] = path
                        text = json.dumps({'Dir': str(tree), 'ImportPath': key, 'GoFiles': [str(path)]})+'\n'
                        text += json.dumps({'Dir': str(tree), 'ImportPath': key[:-5], 'GoFiles': ['test.go']})
                    elif args[:2] == ['go', 'test']:
                        self.assertEqual(['-trimpath', '-mod=readonly', '-c', '-o'], args[2:6])
                        if drift == 'compile-failure':
                            raise MeasurementError('SECRET')
                        binary = Path(args[args.index('-o')+1]); binary.touch(); binaries[binary.stem] = binary
                        self.assertEqual('./'+native.PACKAGES[binary.stem], args[-1])
                    elif args[1] == '-raw':
                        text = ('PeriodType: cpu nanoseconds\nPeriod: 10000000\nSamples:\nsamples/count cpu/nanoseconds\n'
                                '  2 20000000: 1\nLocations\n 1: 0x123 M=1 crypto/internal/fips140/sha256.blockSHANI path:1\nMappings\n')
                        if drift == 'wrong-dispatch':
                            text = text.replace('blockSHANI', 'blockGeneric')
                    elif args[1] == '-top':
                        text = 'Total samples = 20ms (100%)\n'
                    elif any(a.startswith('-test.bench=') for a in args):
                        self.assertEqual(str(binaries['checkpoint']), args[0])
                        self.assertTrue({'-test.cpu=2', '-test.count=1', '-test.run=^$', '-test.benchmem'} <= set(args))
                        self.assertIn('-test.benchtime='+('1s' if benches else '3s'), args)
                        case = next(a.split('=', 1)[1] for a in args if a.startswith('-test.bench=')).replace('^', '').replace('$', '')
                        text += benchmark(case); benches.append(case)
                        if drift == 'bad-timing' and len(benches) == 2:
                            text += benchmark(case)
                        if len(benches) == 41:
                            paths = {'archive': archive, 'source': tree/'test.go', 'header': header,
                                     'testmain': next(iter(generated.values())), 'binary': next(iter(binaries.values())),
                                     'tool': goroot/'bin/go', 'recipe': recipe}
                            if drift in paths:
                                with paths[drift].open('ab') as f:
                                    f.write(b'changed')
                            if drift == 'new-header':
                                (header.parent/'new.h').touch()
                            if drift == 'hardware':
                                hardware[1] = ['sha_ni']
                    elif '-test.run=^'+native.PROBE+'$' in args:
                        self.assertEqual(str(binaries['runtimebundle']), args[0])
                        self.assertTrue({'-test.cpu=2', '-test.count=1', '-test.v'} <= set(args))
                        probes.append(args)
                        text += passed([native.PROBE])
                        if drift != 'missing-probe':
                            text += 'METERING_DIGEST_NATIVE choice=1 elapsed_ns=100\n'
                    else:
                        text += passed(native.CHECKS[Path(args[0]).stem])
                        if drift == 'skipped-correctness':
                            text = text.replace('--- PASS:', '--- SKIP:')
                    log.write_text(text)

                with patch.object(entry, 'run', fake_run), patch.object(native, 'hardware_identity', side_effect=lambda _: copy.deepcopy(hardware)), \
                        patch.object(native, 'recipe_files', return_value={'recipe': recipe}):
                    def run():
                        entry.measure(tree, archive, root, hashlib.sha256(revision.encode()).hexdigest(), output, suite='native-choice')
                    if drift:
                        with self.assertRaises(MeasurementError):
                            run()
                        self.assertFalse(output.exists())
                    else:
                        run()
                        report = json.loads(output.read_text())
                        self.assertNotIn('SECRET', output.read_text()); self.assertNotIn(str(root), output.read_text())
                        self.assertEqual(10, len(probes)); self.assertEqual(41, len(benches)); self.assertEqual(2, len(binaries))
                        self.assertTrue(all(t['choice'] == 1 for t in report['trials']))
                        expected = [f'{bench}/{native.BENCH_SCHEMES[scheme]}' for pair in range(1, 11) for bench in native.CASES.values()
                                    for scheme in (native.SCHEMES if pair%2 else native.SCHEMES[::-1])]
                        self.assertEqual(expected, benches[1:])


if __name__ == '__main__':
    unittest.main()
