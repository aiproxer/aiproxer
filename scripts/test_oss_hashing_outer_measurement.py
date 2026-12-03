import hashlib
import io
import json
from pathlib import Path
import tarfile
import tempfile
import unittest
from unittest.mock import patch

import oss_hashing_outer_measurement as outer
from oss_hashing_measurement import MeasurementError


class OuterTests(unittest.TestCase):
    def test_hardware_requires_complete_schedulable_set(self):
        good = 'sha_ni avx sse4_1 ssse3'
        def info(*flags):
            return '\n\n'.join(f'processor : {i}\nflags : {f}' for i, f in enumerate(flags))
        with patch.object(outer.platform, 'system', return_value='Linux'), patch.object(outer.platform, 'machine', return_value='x86_64'):
            outer.hardware_class(info(good, good), {0, 1}, 'sha-ni')
            outer.hardware_class(info('avx', 'avx'), {0, 1}, 'non-sha-ni')
            for text, affinity, lane in [(info(good, 'avx'), {0, 1}, 'sha-ni'),
                    (info(good, 'avx'), {0, 1}, 'non-sha-ni'),
                    (info('sha_ni avx ssse3'), {0}, 'sha-ni'),
                    (info(good), {0, 1}, 'sha-ni'), (info(good), set(), 'sha-ni'),
                    (info('sha_ni'), {0}, 'non-sha-ni')]:
                with self.assertRaises(MeasurementError):
                    outer.hardware_class(text, affinity, lane)

    def test_timing_exact_and_numeric(self):
        case = outer.ROWS['checkpoint'][0]
        valid = f'{case}-2 123 2.5 ns/op 12 B/op 3 allocs/op\nPASS\n'
        self.assertEqual(outer.timing_row(valid, case, 'base', 1)['ns_op'], 2.5)
        for text in (valid + valid, valid.replace('2.5', 'NaN'), valid.replace('2.5', '0'),
                     valid.replace('123', '0'), valid.replace(case, 'BenchmarkSECRET'), 'PASS\n',
                     valid.replace('12 B/op', '12345678901234567890 B/op'), valid.replace('PASS', 'FAIL')):
            with self.assertRaises(MeasurementError):
                outer.timing_row(text, case, 'base', 1)
        self.assertNotIn('SECRET', json.dumps(outer.timing_row('goos: SECRET\n'+valid, case, 'base', 1)))

    def test_count_rows_require_exact_case_and_keys(self):
        case = outer.ROWS['checkpoint'][0]
        data = outer.expected_counts(case)
        row = 'OUTERCOUNT '+case+' '+json.dumps(data)+'\n'
        self.assertEqual(outer.count_rows(row, [case], 'base-count')[0]['LeafBytes'], 1 << 20)
        for raw in ('', row+row, row.replace('LeafBytes', 'SECRET'), row.replace('1048576', '0'),
                    row.replace('1048576', 'true'), row.replace('1048576', 'NaN'), row.replace('1048576', '1048576,"LeafBytes":1048576')):
            with self.assertRaises(MeasurementError):
                outer.count_rows(raw, [case], 'base-count')

    def test_nonempty_correctness_and_subtests(self):
        for text in ('PASS\n', '=== RUN   TestA\nPASS\n', '--- PASS: TestA (0.00s)\nPASS\n',
                     '=== RUN   TestA\n--- SKIP: TestA (0.00s)\nPASS\n'):
            with self.assertRaises(MeasurementError):
                outer.check_tests(text, {'TestA'})
        outer.check_tests('=== RUN   TestA\n--- PASS: TestA (0.00s)\nPASS\n', {'TestA'})

    def test_profile_samples_and_dispatch(self):
        raw = ('PeriodType: cpu nanoseconds\nPeriod: 10000000\nSamples:\nsamples/count cpu/nanoseconds\n'
               '  2 20000000: 1 2\nLocations\n'
               ' 1: 0x123 M=1 crypto/internal/fips140/sha256.blockSHANI path:1\n'
               ' 2: 0x124 M=1 internal/blobread.DigestText path:2\nMappings\n')
        parsed = outer.profile_breakdown(raw)
        self.assertEqual(parsed['sha256_shani_ns'], 20000000)
        self.assertEqual(parsed['leaf_hash_ns'], 20000000)
        for invalid in (raw.replace('2 20000000', '2 10000000'), raw.replace('1 2\nLocations', '1 3\nLocations'),
                        raw.replace('  2 20000000: 1 2', 'unparsed SECRET'), raw.replace('  2 20000000: 1 2\n', '')):
            with self.assertRaises(MeasurementError):
                outer.profile_breakdown(invalid)

    def test_archive_matches_revision_and_exact_tree(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            tree = root/'tree'; tree.mkdir()
            (tree/'go.mod').write_bytes(b'test')
            archive = root/'source.tar'
            revision = 'a'*40
            with tarfile.open(archive, 'w', pax_headers={'comment': revision}) as tar:
                member = tarfile.TarInfo('go.mod'); member.size = 4; member.mode = 0o644
                tar.addfile(member, io.BytesIO(b'test'))
            digest = hashlib.sha256(revision.encode()).hexdigest()
            identity = outer.source_identity(tree, archive, digest)
            self.assertEqual(identity, outer.source_identity(tree, archive, digest))
            with self.assertRaises(MeasurementError):
                outer.source_identity(tree, archive, 'b'*64)
            (tree/'go.mod').write_bytes(b'evil')
            with self.assertRaises(MeasurementError):
                outer.source_identity(tree, archive, digest)
            (tree/'go.mod').write_bytes(b'test'); (tree/'extra').touch()
            with self.assertRaises(MeasurementError):
                outer.source_identity(tree, archive, digest)

    def test_final_allowlist_rejects_bad_rows(self):
        timings = [{'case':case, 'variant':v, 'pair':pair, 'iterations':100,
                    'ns_op':23.4, 'bytes_op':0, 'allocs_op':0}
                   for group in outer.ROWS.values() for case in group
                   for v in outer.VARIANTS[:2] for pair in range(1, 11)]
        counts = [{'case':case, 'variant':v, **outer.expected_counts(case)}
                  for group in outer.ROWS.values() for case in group for v in outer.VARIANTS[2:]]
        profiles = []
        for v in outer.VARIANTS[:2]:
            for _, case in outer.PROFILE_CASES:
                m = dict.fromkeys((*outer.BUCKETS, *outer.DISPATCH), 0)
                m['cpu_sample_ns'] = 100
                if 'LegacyInline' in case:
                    m['sha256_generic_ns'] = m['leaf_hash_ns'] = 100
                else:
                    m['sha256_generic_ns' if v == 'base' else 'sha512_generic_ns'] = 100
                    m['ordered_outer_hash_ns' if 'Structured' in case else 'billable_outer_hash_ns'] = 100
                profiles.append({'case':case, 'variant':v, **m})
        outer.validate_rows(timings, counts, profiles, 'non-sha-ni')
        for row in ({**timings[0], 'secret': 'SENTINEL'}, {**timings[0], 'variant':'SENTINEL'},
                    {**timings[0], 'ns_op':float('nan')}, {**timings[0], 'pair':True}, timings[1]):
            with self.assertRaises(MeasurementError):
                outer.validate_rows([row, *timings[1:]], counts, profiles, 'non-sha-ni')
        for bad in (counts[:-1], [counts[1], *counts[1:]], [{**counts[0], 'LeafBytes':True}, *counts[1:]]):
            with self.assertRaises(MeasurementError):
                outer.validate_rows(timings, bad, profiles, 'non-sha-ni')
        for bad in (profiles[:-1], [profiles[1], *profiles[1:]], [{**profiles[0], 'cpu_sample_ns':99}, *profiles[1:]]):
            with self.assertRaises(MeasurementError):
                outer.validate_rows(timings, counts, bad, 'non-sha-ni')
        with self.assertRaises(MeasurementError):
            outer.validate_rows(timings, counts, profiles, 'sha-ni')

    def test_compiled_closure_normalizes_roots_and_rejects_missing_inputs(self):
        def closure(root):
            root.mkdir()
            tree = root/'tree'; tree.mkdir()
            mod = root/'modules'; mod.mkdir()
            std = root/'stdlib'; std.mkdir()
            cache = root/'cache'; cache.mkdir()
            include = std/'pkg/include'; include.mkdir(parents=True)
            for name in ('textflag.h', 'funcdata.h'):
                (include/name).write_text(name)
            for path in (tree/'go.mod', tree/'go.sum', tree/'main.go', mod/'m.go', std/'s.go', cache/'generated'):
                path.write_text(path.name)
            over = root/'overlay.json'; over.write_text('{"Replace":{}}')
            packages = [{'Dir':str(tree), 'ImportPath':'x', 'GoFiles':['main.go'], 'TestGoFiles':['unused.go']},
                        {'Dir':str(mod), 'ImportPath':'m', 'GoFiles':['m.go']},
                        {'Dir':str(std), 'ImportPath':'s', 'GoFiles':['s.go']},
                        {'Dir':str(tree), 'ImportPath':'x.test', 'GoFiles':[str(cache/'generated')]}]
            env = {'GOROOT':str(std), 'GOMODCACHE':str(mod), 'GOCACHE':str(cache)}
            raw = '\n'.join(json.dumps(p) for p in packages)
            inputs, paths = outer.compiled_inputs(tree, over, raw, env)
            self.assertEqual({'source/go.mod','source/go.sum','source/main.go','modules/m.go','stdlib/s.go','testmain/x.test',
                              'stdlib/pkg/include/textflag.h','stdlib/pkg/include/funcdata.h'}, set(inputs))
            (include/'textflag.h').write_text('changed assembly input')
            changed, _ = outer.compiled_inputs(tree, over, raw, env)
            self.assertEqual({'stdlib/pkg/include/textflag.h'}, {key for key in inputs if inputs[key] != changed[key]})
            (include/'funcdata.h').unlink()
            with self.assertRaises(MeasurementError):
                outer.compiled_inputs(tree, over, raw, env)
            (include/'funcdata.h').write_text('funcdata.h')
            (tree/'main.go').unlink()
            with self.assertRaises(MeasurementError):
                outer.compiled_inputs(tree, over, raw, env)
            return inputs
        with tempfile.TemporaryDirectory() as tmp:
            self.assertEqual(closure(Path(tmp)/'first'), closure(Path(tmp)/'second'))

    def test_recipe_identity_tracks_contents(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = Path(tmp)/'fixture'; p.write_bytes(b'a')
            first = outer.file_identity({'fixture': p})
            p.write_bytes(b'b')
            self.assertNotEqual(first, outer.file_identity({'fixture': p}))


if __name__ == '__main__':
    unittest.main()
