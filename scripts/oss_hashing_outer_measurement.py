"""Opt-in stock vs experimental outer SHA-2 comparison, on an exact OSS archive.

The candidate is deliberately not a compatible fingerprint scheme. Generated
sources, command logs, profiles and executables stay in disposable scratch.
"""
import hashlib
import json
import math
import os
from pathlib import Path
import platform
import re
import tarfile

from oss_hashing_measurement import MeasurementError, ROW

HERE = Path(__file__).resolve().parent
FIXTURES = HERE / 'oss-hashing-outer-fixtures'
C = 'internal/core/metering/checkpoint'
J = 'internal/canonicaljson'
B = 'internal/blobread'
T = 'internal/core/runtime'
PACKAGES = {'checkpoint': C, 'runtime': T, 'blobread': B, 'diag': 'internal/core/diag',
            'spill': 'internal/core/spill', 'canonicaljson': J}
CASES = ('LegacyInline1MiB', 'OrderedInline1MiB', 'LegacyVerifiedSpill1MiB',
         'OrderedVerifiedSpill1MiB', 'LegacyFallback1MiB', 'OrderedFallback1MiB',
         'OrderedStructured4KiB', 'OrderedStructured64KiB', 'OrderedStructured1MiB',
         'LegacySchema4KiB', 'LegacySchema64KiB', 'LegacySchema1MiB')
ATTEMPTS = ('LegacyInline1MiB', 'LegacyVerifiedSpill1MiB', 'LegacyFallback1MiB', 'LegacySchemaAggregate1MiB')
ROWS = {'checkpoint': [f'BenchmarkOuter{x}/{c}' for x in ('Freeze', 'Check') for c in CASES],
        'runtime': [f'BenchmarkOuterAttempt/{x}/{c}' for x in ('Owned', 'Exposed') for c in ATTEMPTS]}
PROFILE_CASES = [('checkpoint', 'BenchmarkOuterFreeze/'+c) for c in
                 ('LegacyInline1MiB', 'OrderedVerifiedSpill1MiB', 'OrderedStructured1MiB', 'LegacySchema1MiB')]
PROFILE_CASES.append(('runtime', 'BenchmarkOuterAttempt/Exposed/LegacySchemaAggregate1MiB'))
VARIANTS = ('base', 'candidate', 'base-count', 'candidate-count')
COUNT_KEYS = ('BillableNew', 'BillableWrite', 'BillableBytes', 'BillableSum', 'OrderedNew',
              'OrderedWrite', 'OrderedBytes', 'OrderedSum', 'LeafHashes', 'LeafBytes',
              'LeafBlobOpens', 'LeafBlobReads', 'LeafBlobReadBytes', 'VerifiedReuses')
BUCKETS = ('leaf_hash_ns', 'billable_outer_hash_ns', 'ordered_outer_hash_ns', 'other_hash_ns',
           'named_blob_io_ns', 'named_normalization_ns', 'residual_ns')
DISPATCH = ('sha256_shani_ns', 'sha256_generic_ns', 'sha256_avx2_ns', 'sha512_generic_ns', 'sha512_avx2_ns')
LIMIT = 2**53-1


def need(ok):
    if not ok:
        raise MeasurementError('Outer measurement gate failed.')


def sha(path):
    with path.open('rb') as f:
        return hashlib.file_digest(f, 'sha256').hexdigest()


def digest(data):
    return hashlib.sha256(json.dumps(data, sort_keys=True, separators=(',', ':')).encode()).hexdigest()


def file_identity(files):
    return digest({name: sha(path) for name, path in files.items()})


def strict_json(text):
    def pairs(items):
        result = dict(items)
        need(len(result) == len(items))
        return result
    try:
        return json.loads(text, object_pairs_hook=pairs)
    except ValueError as error:
        raise MeasurementError('Invalid measurement JSON.') from error


def hardware_class(cpuinfo, affinity, lane):
    need(platform.system() == 'Linux' and platform.machine() == 'x86_64')
    flags = {}
    for block in cpuinfo.strip().split('\n\n'):
        fields = dict((key.strip(), value.strip()) for key, _, value in
                      (line.partition(':') for line in block.splitlines()))
        need('processor' in fields and 'flags' in fields and fields['flags'])
        cpu = int(fields['processor'])
        need(cpu not in flags)
        flags[cpu] = set(fields['flags'].split())
    need(bool(affinity) and affinity <= flags.keys())
    required = {'sha_ni', 'avx', 'sse4_1', 'ssse3'}
    if lane == 'sha-ni':
        need(all(required <= flags[cpu] for cpu in affinity))
    else:
        need(lane == 'non-sha-ni' and all('sha_ni' not in flags[cpu] for cpu in affinity))
    return {cpu: sorted(flags[cpu]) for cpu in sorted(affinity)}


def hardware_identity(lane):
    # sched_getaffinity includes kernel cpuset restrictions. Linux exposes AVX
    # only when OS support is available; actual Go dispatch is checked below.
    return hardware_class(Path('/proc/cpuinfo').read_text(), os.sched_getaffinity(0), lane)


def source_identity(tree, archive, source_digest):
    need(bool(re.fullmatch(r'[0-9a-f]{64}', source_digest)))
    files = {}
    with tarfile.open(archive, 'r:') as tar:
        for entry in tar:
            if entry.isdir():
                continue
            path = Path(entry.name)
            need(entry.isfile() and not path.is_absolute() and '..' not in path.parts)
            name = path.as_posix()
            need(name not in files)
            target = tree / path
            need(target.is_file() and not target.is_symlink() and target.resolve().is_relative_to(tree))
            with tar.extractfile(entry) as f:
                expected = hashlib.file_digest(f, 'sha256').hexdigest()
            need(sha(target) == expected and bool(target.stat().st_mode & 0o111) == bool(entry.mode & 0o111))
            files[name] = expected
        # git archive embeds the actual selected revision, not an arbitrary supplied label.
        revision = tar.pax_headers.get('comment', '')
        need(bool(re.fullmatch(r'[0-9a-f]{40}', revision)))
        need(hashlib.sha256(revision.encode()).hexdigest() == source_digest)
    actual = set()
    for path in tree.rglob('*'):
        need(not path.is_symlink() and (path.is_file() or path.is_dir()))
        if path.is_file():
            actual.add(path.relative_to(tree).as_posix())
    need(bool(files) and actual == files.keys())
    return {'source_revision_sha256': source_digest, 'export_archive_sha256': sha(archive),
            'source_tree_sha256': digest(files)}


def timing_row(raw, case, variant, pair):
    lines = [line.strip() for line in raw.splitlines() if line.strip().startswith('Benchmark')]
    need(len(lines) == 1 and 'PASS' in raw.splitlines())
    match = ROW.fullmatch(lines[0])
    need(match is not None and match[1] == case+'-2' and match[4] is None)
    _, iterations, ns, _, allocated, allocations = match.groups()
    row = {'case': case, 'variant': variant, 'pair': pair, 'iterations': int(iterations),
           'ns_op': float(ns), 'bytes_op': int(allocated), 'allocs_op': int(allocations)}
    need(0 < row['iterations'] <= LIMIT and 0 < row['ns_op'] <= LIMIT and math.isfinite(row['ns_op']))
    need(0 <= row['bytes_op'] <= LIMIT and 0 <= row['allocs_op'] <= LIMIT)
    return row


def expected_counts(case):
    # Exact fixed fixture frame lengths, writes and leaf operations. An archive
    # that changes these contracts must be reviewed, not silently rebaselined.
    name = case.split('/')[-1]
    values = {
        # billable bytes/writes, ordered bytes/writes, leaf hashes/bytes, opens/reads/read bytes/reuses
        'LegacyInline1MiB': (116, 1, 0, 0, 2, 1048576, 0, 0, 0, 0),
        'OrderedInline1MiB': (59, 1, 634, 2, 1, 1048576, 0, 0, 0, 0),
        'LegacyVerifiedSpill1MiB': (116, 1, 0, 0, 1, 0, 1, 0, 0, 1),
        'OrderedVerifiedSpill1MiB': (59, 1, 634, 2, 0, 0, 1, 0, 0, 1),
        'LegacyFallback1MiB': (116, 1, 0, 0, 2, 1048576, 1, 33, 1048576, 0),
        'OrderedFallback1MiB': (59, 1, 634, 2, 1, 1048576, 1, 33, 1048576, 0),
        'OrderedStructured4KiB': (59, 1, 4664, 6, 0, 0, 0, 0, 0, 0),
        'OrderedStructured64KiB': (59, 1, 66104, 66, 0, 0, 0, 0, 0, 0),
        'OrderedStructured1MiB': (59, 1, 1049144, 1026, 0, 0, 0, 0, 0, 0),
        'LegacySchema4KiB': (4225, 9, 0, 0, 2, 6, 0, 0, 0, 0),
        'LegacySchema64KiB': (65666, 129, 0, 0, 2, 6, 0, 0, 0, 0),
        'LegacySchema1MiB': (1048708, 2049, 0, 0, 2, 6, 0, 0, 0, 0),
        'LegacySchemaAggregate1MiB': (1049055, 2049, 0, 0, 2, 6, 0, 0, 0, 0),
    }
    b, bw, o, ow, lh, lb, opens, reads, rb, reuses = values[name]
    mult = 2 if '/Exposed/' in case else 1
    return dict(zip(COUNT_KEYS, (x*mult for x in (1, bw, b, 1, int(o>0), ow, o, int(o>0), lh, lb, opens, reads, rb, reuses))))


def count_rows(raw, cases, variant):
    found = {}
    for line in raw.splitlines():
        if not line.startswith('OUTERCOUNT'):
            continue
        fields = line.split(' ', 2)
        need(len(fields) == 3 and fields[0] == 'OUTERCOUNT')
        _, case, payload = fields
        need(case in cases and case not in found)
        data = strict_json(payload)
        need(isinstance(data, dict) and data.keys() == set(COUNT_KEYS))
        need(all(type(x) is int and 0 <= x <= LIMIT for x in data.values()))
        need(data == expected_counts(case))
        found[case] = {'variant': variant, 'case': case, **data}
    need(bool(cases) and found.keys() == set(cases))
    return list(found.values())


def check_tests(raw, expected):
    runs = re.findall(r'^=== RUN\s+(\S+)\s*$', raw, re.M)
    passes = re.findall(r'^\s*--- PASS: (\S+) \(', raw, re.M)
    need(bool(expected) and 'PASS' in raw.splitlines())
    need(len(set(runs)) == len(runs) and set(runs) == set(passes) and len(passes) == len(runs))
    need(expected <= set(passes) and {x for x in runs if '/' not in x} == {x for x in expected if '/' not in x})


def profile_breakdown(raw):
    need(raw.startswith('PeriodType: cpu nanoseconds\n'))
    period = re.search(r'^Period: (\d+)$', raw, re.M)
    need(period is not None and int(period[1]) == 10000000)
    parts = raw.split('Samples:\n')
    need(len(parts) == 2 and parts[1].count('\nLocations\n') == 1)
    samples, locations = parts[1].split('\nLocations\n')
    need(locations.count('\nMappings\n') == 1)
    locations = locations.split('\nMappings\n')[0]
    frames = {}
    idx = None
    for line in locations.splitlines():
        match = re.match(r'^\s*(\d+):\s+0x[0-9a-f]+\b', line)
        if match:
            idx = int(match[1]); need(idx not in frames); frames[idx] = line
        elif line.strip():
            need(idx is not None and line.startswith(' ')); frames[idx] += ' '+line.strip()
    lines = samples.splitlines()
    need(bool(lines) and lines[0].strip() == 'samples/count cpu/nanoseconds')
    result = dict.fromkeys((*BUCKETS, *DISPATCH, 'cpu_sample_ns'), 0)
    for line in lines[1:]:
        match = re.fullmatch(r'\s*(\d+)\s+(\d+):\s+([\d ]+)\s*', line)
        need(match is not None)
        n, value = int(match[1]), int(match[2]); ids = [int(i) for i in match[3].split()]
        need(n > 0 and value == n*int(period[1]) and bool(ids) and all(i in frames for i in ids))
        leaf = frames[ids[0]]; stack = ' '.join(frames[i] for i in ids)
        result['cpu_sample_ns'] += value
        block = re.search(r'crypto/internal/fips140/(sha256|sha512)\.block(SHANI|Generic|AVX2)\b', leaf)
        if block:
            dispatch = block[1]+'_'+block[2].lower()+'_ns'; need(dispatch in DISPATCH); result[dispatch] += value
        if re.search(r'crypto/(?:internal/\S+/)?(?:sha256|sha512)\.', leaf):
            if re.search(r'blobread\.(?:Digest|DigestText)\b', stack) or ('crypto/sha256.Sum256' in stack and 'checkpoint.writeMessages' in stack):
                bucket = 'leaf_hash_ns'
            elif 'canonicaljson.SumCall' in stack and 'checkpoint.billableSum' in stack:
                bucket = 'ordered_outer_hash_ns'
            elif 'checkpoint.billableSum' in stack:
                bucket = 'billable_outer_hash_ns'
            else:
                bucket = 'other_hash_ns'
        elif re.search(r'(?:syscall|internal/poll|os\.).*(?:Read|Open|Stat|Syscall)', leaf) and re.search(r'spill|blobread|ContentBlob', stack):
            bucket = 'named_blob_io_ns'
        elif re.search(r'rawIdentity|rawCompact|jsonshape|encoding/json.*Valid', leaf):
            bucket = 'named_normalization_ns'
        else:
            bucket = 'residual_ns'
        result[bucket] += value
    need(0 < result['cpu_sample_ns'] <= LIMIT and sum(result[k] for k in BUCKETS) == result['cpu_sample_ns'])
    need(sum(result[k] for k in DISPATCH) <= sum(result[k] for k in BUCKETS[:4]))
    return result


def verify_profile_total(top, result):
    # The pprof top report rounds display units. Its independent total must
    # reconcile with the exact raw count*period sum to display precision.
    match = re.search(r'Total samples = ([\d.]+)(ns|us|ms|s) \(', top)
    need(match is not None)
    scale = {'ns': 1, 'us': 1000, 'ms': 1000000, 's': 1000000000}[match[2]]
    decimals = len(match[1].partition('.')[2])
    need(abs(float(match[1])*scale - result['cpu_sample_ns']) <= scale*10**(-decimals)/2 + 1)


def check_dispatch(profiles, lane):
    for variant in VARIANTS[:2]:
        group = {row['case']: row for row in profiles if row['variant'] == variant}
        need(group.keys() == {case for _, case in PROFILE_CASES})
        inline = group['BenchmarkOuterFreeze/LegacyInline1MiB']
        need(inline['leaf_hash_ns'] > 0)
        if lane == 'sha-ni':
            need(inline['sha256_shani_ns'] > 0 and all(not (r['sha256_generic_ns'] or r['sha256_avx2_ns']) for r in group.values()))
        else:
            need(inline['sha256_generic_ns'] + inline['sha256_avx2_ns'] > 0 and all(not r['sha256_shani_ns'] for r in group.values()))
        for case in ('BenchmarkOuterFreeze/LegacySchema1MiB', 'BenchmarkOuterFreeze/OrderedStructured1MiB'):
            row = group[case]
            bucket = 'ordered_outer_hash_ns' if 'Structured' in case else 'billable_outer_hash_ns'
            need(row[bucket] > 0)
            if variant == 'candidate':
                need(row['sha512_generic_ns'] + row['sha512_avx2_ns'] > 0)


def replace(text, old, new):
    need(text.count(old) == 1)
    return text.replace(old, new, 1)


def overlay(tree, dest, variant):
    dest.mkdir()
    mapping = {}

    def put(path, content):
        target = dest / path.replace('/', '_')
        target.write_text(content)
        mapping[str(tree / path)] = str(target)

    def template(name):
        return (FIXTURES / (name+'.go.txt')).read_text()

    candidate = variant.startswith('candidate')
    count = variant.endswith('-count')
    for species, package, name in [('checkpoint_test', C, 'checkpoint'), ('runtime', T, 'runtime')]:
        put(package+'/zz_outer_fixture_test.go', template('fixture').replace('PACKAGE', species))
        put(package+'/zz_outer_measure_test.go', template(name))
        if count:
            put(package+'/zz_outer_counts_test.go', template(name+'-count'))
    path = T+'/authority_test_helpers_test.go'
    text = (tree/path).read_text()
    for name in ('newAuthorityRuntimeTestExecutorWithStore', 'authorityOpenRequest'):
        text = replace(text, f'func {name}(t *testing.T,', f'func {name}(t testing.TB,')
    put(path, text)
    w, j, b = C+'/widening.go', J+'/stable_json.go', B+'/digest.go'
    ws, js, bs = ((tree/p).read_text() for p in (w, j, b))
    ctor = 'sha512.New512_256()' if candidate else 'sha256.New()'
    if candidate:
        ws = replace(ws, '"crypto/sha256"', '"crypto/sha256"\n "crypto/sha512"')
        js = replace(js, '"crypto/sha256"', '"crypto/sha256"\n "crypto/sha512"')
    if candidate or count:
        wctor = f'blobread.OuterMeasureHash({ctor}, false)' if count else ctor
        jctor = f'blobread.OuterMeasureHash({ctor}, true)' if count else ctor
        ws = replace(ws, 'w := fingerprintWriter{h: sha256.New()}', f'w := fingerprintWriter{{h: {wctor}}}')
        js = replace(js, '"io"', '"io"\n "hash"')
        js = replace(js, 'h := sha256.New()\n\tif metering {',
                     'var h hash.Hash\n if metering { h = '+jctor+' } else { h = sha256.New() }\n if metering {')
        put(j, js)
    if count:
        ws = replace(ws, 'sha256.Sum256(p.Content)', 'blobread.OuterMeasureLeaf(p.Content)')
        if candidate:
            ws = replace(ws, '"crypto/sha256"', '')
        bs = replace(bs, '"io"', '"io"\n "hash"\n "sync"')
        bs = replace(bs, 'r, err := blob.Open()', 'outerMeasureAdd(func(c *OuterMeasureCounts){c.LeafBlobOpens++})\n r, err := blob.Open()')
        bs = replace(bs, 'return verified.sum, nil', 'outerMeasureAdd(func(c *OuterMeasureCounts){c.VerifiedReuses++})\n return verified.sum, nil')
        bs = replace(bs, 'walkReader(r, blob.Len(),', 'walkReader(outerMeasureReader{r}, blob.Len(),')
        bs = replace(bs, 'h.Sum(sum[:0])\n\treturn sum, nil', 'h.Sum(sum[:0])\n outerMeasureAdd(func(c *OuterMeasureCounts){c.LeafHashes++; c.LeafBytes+=blob.Len()})\n return sum, nil')
        bs = replace(bs, 'func DigestText(text string) [32]byte {', 'func DigestText(text string) [32]byte {\n outerMeasureAdd(func(c *OuterMeasureCounts){c.LeafHashes++; c.LeafBytes+=int64(len(text))})')
        put(b, bs+template('count'))
    if candidate or count:
        put(w, ws)
    result = dest/'overlay.json'
    result.write_text(json.dumps({'Replace': mapping}))
    return result


CHECKS = {
    'checkpoint': ('TestCheckpointWidening_OrderedCustomOutputGrammar', 'TestCheckpointWidening_OrderedRawBlobsMustBeReadableJSON',
                   'TestCheckpointWidening_OrderedOptionalRaw', 'TestCheckpointWidening_UsesLogicalBlobPayload',
                   'TestBillableFingerprint_V2Encoding', 'TestAssertNotWidened_DetectsAddedMessage',
                   'TestAssertNotWidened_AllowsMaxOutputNarrowing', 'TestCheckNotWidenedKeepsNarrowedBound',
                   'TestCheckNotWidenedRejectsOrderedChangeAfterNarrowing', 'TestBillableFingerprint_ignoresReasoningUnlessKindReasoning',
                   'TestBillableFingerprint_includesReasoningPayload', 'TestBillableFingerprint_reasoningLengthFrameNoCollision',
                   'TestBillableV2VerifiedSpillParityAndWidening', 'TestOuterMeasurementContracts'),
    'runtime': ('TestPreviewClampBillableFreeze', 'TestPreviewClampBillableFreezeFourIterations',
                'TestBackendIngressBillableFreezeRejectsPreflightMutation', 'TestBackendIngressOwnedCallRequiresOnlyOneBillableRead',
                'TestBackendIngressBillableFreezeRejectsClampCallbackMutation', 'TestOuterAttemptMeasurementContracts'),
    'blobread': ('TestDigestOnlyReusesOwnedVerifiedProof',),
    'diag': ('TestStableCallSum_PreviousByteABI', 'TestOrderedMeteringSum_DoesNotCopyPaddedCustomOutput'),
    'spill': ('TestSession_VerifiedDigestRequiresLiveCompleteExtent',),
    'canonicaljson': ('TestSumCallBatchesOrderedBlobReads',),
}


def objects(raw):
    decoder = json.JSONDecoder()
    pos = 0
    while pos < len(raw):
        while pos < len(raw) and raw[pos].isspace():
            pos += 1
        if pos == len(raw):
            break
        value, pos = decoder.raw_decode(raw, pos)
        yield value


def compiled_inputs(tree, over, raw, goenv):
    mapping = {} if over is None else json.loads(over.read_text())['Replace']
    roots = {'source': tree, 'stdlib': Path(goenv['GOROOT']), 'modules': Path(goenv['GOMODCACHE'])}
    cache = Path(goenv['GOCACHE'])
    inputs = {}
    paths = {}

    def add(path, generated=None):
        actual = Path(mapping.get(str(path), str(path)))
        need(actual.is_file())
        if generated:
            need(path.is_relative_to(cache))
            key = 'testmain/'+generated
        else:
            key = next((name+'/'+path.relative_to(root).as_posix() for name, root in roots.items() if path.is_relative_to(root)), None)
            need(key is not None)
        value = sha(actual)
        need(key not in inputs or inputs[key] == value)
        inputs[key] = value
        paths[key] = str(actual)

    for package in objects(raw):
        need(not package.get('Error') and not package.get('DepsErrors'))
        directory = Path(package['Dir'])
        # go list -test emits separate package variants with internal/external
        # test files and their embeds already merged into GoFiles/EmbedFiles.
        for field in ('GoFiles', 'CgoFiles', 'SFiles', 'HFiles', 'SysoFiles',
                      'EmbedFiles', 'CFiles', 'CXXFiles', 'FFiles', 'MFiles', 'SwigFiles', 'SwigCXXFiles'):
            for file in package.get(field, []):
                path = directory/file
                generated = package['ImportPath'] if field == 'GoFiles' and package['ImportPath'].endswith('.test') and path.is_relative_to(cache) else None
                add(path, generated)
        gomod = (package.get('Module') or {}).get('GoMod')
        if gomod:
            add(Path(gomod))
    for path in (tree/'go.mod', tree/'go.sum'):
        add(path)
    include = roots['stdlib']/'pkg/include'
    need(include.is_dir() and all((include/name).is_file() for name in ('textflag.h', 'funcdata.h')))
    for path in sorted(include.glob('*.h')):
        add(path)
    for path in mapping:
        need('source/'+Path(path).relative_to(tree).as_posix() in inputs)
    need(len(inputs) > 0)
    return inputs, paths


def compare_inputs(manifests):
    for base, candidate in [('base', 'candidate'), ('base-count', 'candidate-count')]:
        left, right = manifests[base], manifests[candidate]
        need(left.keys() == right.keys())
        need({k for k in left if left[k] != right[k]} == {'source/'+C+'/widening.go', 'source/'+J+'/stable_json.go'})


def measure_outer(tree, archive, scratch, source_digest, output, env, run, lane='sha-ni', prepare_only=False):
    work = scratch/'outer-sha2'
    work.mkdir(mode=0o700)
    need(not output.exists())
    recipe = {'driver': Path(__file__), 'entrypoint': HERE/'oss_hashing_measurement.py'}
    fixtures = {p.name: p for p in FIXTURES.iterdir() if p.is_file()}
    need(set(fixtures) == {'guards.json', 'fixture.go.txt', 'checkpoint.go.txt', 'checkpoint-count.go.txt', 'runtime.go.txt', 'runtime-count.go.txt', 'count.go.txt'})
    recipe.update(fixtures)
    recipe_id = file_identity(recipe)
    fixture_id = file_identity(fixtures)
    source = source_identity(tree, archive, source_digest)
    for name, expected in json.loads((FIXTURES/'guards.json').read_text()).items():
        need(sha(tree/name) == expected)
    hardware = hardware_identity(lane)
    tmp = work/'tmp'; tmp.mkdir()
    env = dict(env, TMPDIR=str(tmp), GOCACHE=str(work/'go-cache'))

    def command(name, args, cwd=tree):
        need(hardware_identity(lane) == hardware)
        log = work/(name+'.log')
        need(not log.exists())
        run([str(arg) for arg in args], cwd, env, log)
        need(hardware_identity(lane) == hardware)
        return log.read_text(errors='replace')

    goenv = strict_json(command('goenv', ['go', 'env', '-json', 'GOROOT', 'GOMODCACHE', 'GOCACHE', 'GOVERSION', 'GOOS', 'GOARCH', 'GOAMD64', 'CGO_ENABLED', 'GOENV', 'GOFLAGS', 'GOWORK', 'GOEXPERIMENT', 'GOFIPS140', 'GOTOOLCHAIN']))
    need(all(goenv.get(k) == v for k,v in {'GOVERSION':'go1.26.11', 'GOOS':'linux', 'GOARCH':'amd64', 'GOAMD64':'v1', 'CGO_ENABLED':'0', 'GOFLAGS':'', 'GOEXPERIMENT':'', 'GOFIPS140':'off', 'GOTOOLCHAIN':'local'}.items()))
    need(env['GOENV'] == 'off' and goenv['GOENV'] in ('', 'off') and goenv['GOWORK'] == 'off')
    goroot = Path(goenv['GOROOT'])
    tools = {'go': goroot/'bin/go', **{name:goroot/'pkg/tool/linux_amd64'/name for name in ('compile', 'asm', 'link', 'vet')}}
    pprof = work/'pprof'
    command('build-pprof', ['go', 'build', '-trimpath', '-mod=readonly', '-o', pprof, 'cmd/pprof'])
    tools['pprof'] = pprof
    toolchain = file_identity(tools)
    manifests, paths, binaries, overlays = {}, {}, {}, {}
    build_flags = ['-trimpath', '-mod=readonly']
    for variant in VARIANTS:
        over = overlay(tree, work/variant, variant)
        overlays[variant] = sha(over)
        packages = list(ROWS if variant.endswith('-count') else PACKAGES)
        raw = command('list-'+variant, ['go', 'list', *build_flags, '-deps', '-test', '-json', '-overlay='+str(over), *('./'+PACKAGES[p] for p in packages)])
        manifests[variant], paths[variant] = compiled_inputs(tree, over, raw, goenv)
        binaries[variant] = {}
        for package in packages:
            binary = work/variant/(package+'.test')
            command('build-'+variant+'-'+package, ['go', 'test', *build_flags, '-c', '-overlay='+str(over), '-o', binary, './'+PACKAGES[package]])
            binaries[variant][package] = sha(binary)
    compare_inputs(manifests)
    (work/'compiled-inputs.json').write_text(json.dumps(manifests, sort_keys=True))
    (work/'binary-identities.json').write_text(json.dumps(binaries, sort_keys=True))

    def verify():
        need(source_identity(tree, archive, source_digest) == source)
        need(file_identity(recipe) == recipe_id and file_identity(tools) == toolchain)
        for variant in VARIANTS:
            need(sha(work/variant/'overlay.json') == overlays[variant])
            need(all(sha(Path(path)) == manifests[variant][key] for key, path in paths[variant].items()))
            need(all(sha(work/variant/(p+'.test')) == h for p,h in binaries[variant].items()))

    def binary_run(variant, package, name, *args):
        return command(name, [work/variant/(package+'.test'), '-test.cpu=2', '-test.timeout=15m', *args], work)

    def bench(variant, package, name, case, duration, *flags):
        selection = '/'.join('^'+segment+'$' for segment in case.split('/'))
        return binary_run(variant, package, name, '-test.run=^$', '-test.bench='+selection,
                          '-test.benchmem', '-test.benchtime='+duration, '-test.count=1', *flags)

    verify()
    for variant in VARIANTS[:2]:
        for package, tests in CHECKS.items():
            tests = set(tests)
            if variant == 'candidate':
                tests.discard('TestBillableFingerprint_V2Encoding')
            raw = binary_run(variant, package, 'check-'+variant+'-'+package, '-test.run=^('+'|'.join(sorted(tests))+')$', '-test.v', '-test.count=1')
            if package in ROWS:
                name, cases = ('TestOuterMeasurementContracts', CASES) if package == 'checkpoint' else ('TestOuterAttemptMeasurementContracts', ATTEMPTS)
                tests.update(name+'/'+case for case in cases)
            check_tests(raw, tests)
    counts = []
    for variant in VARIANTS[2:]:
        for package, cases in ROWS.items():
            raw = binary_run(variant, package, 'count-'+variant+'-'+package, '-test.run=^TestOuterMeasurementCounts$', '-test.v', '-test.count=1')
            check_tests(raw, {'TestOuterMeasurementCounts', *('TestOuterMeasurementCounts/'+case.split('/')[-1] for case in cases)})
            counts.extend(count_rows(raw, cases, variant))
    profiles = []
    for variant in VARIANTS[:2]:
        for package, case in PROFILE_CASES:
            name = 'profile-'+variant+'-'+case.replace('/', '-')
            prof = work/(name+'.pprof')
            raw = bench(variant, package, name, case, '3s', '-test.cpuprofile='+str(prof))
            timing_row(raw, case, variant, 1)
            binary = work/variant/(package+'.test')
            raw = command(name+'-raw', [pprof, '-raw', binary, prof])
            top = command(name+'-top', [pprof, '-top', '-cum', binary, prof])
            result = profile_breakdown(raw)
            verify_profile_total(top, result)
            profiles.append({'variant':variant, 'case':case, **result})
    check_dispatch(profiles, lane)
    verify()
    if prepare_only:
        return
    timings = []
    for pair in range(1, 11):
        for package, cases in ROWS.items():
            for case in cases:
                for variant in (VARIANTS[:2] if pair%2 else VARIANTS[:2][::-1]):
                    name = f'pair-{pair:02d}-{variant}-'+case.replace('/', '-')
                    timings.append(timing_row(bench(variant, package, name, case, '1s'), case, variant, pair))
    verify()
    validate_rows(timings, counts, profiles, lane)
    report = {**source, 'suite':'outer-sha2', 'hardware':lane, 'hardware_affinity_sha256':digest(hardware),
              'affinity_cpu_count':len(hardware), 'recipe_sha256':recipe_id, 'fixture_sha256':fixture_id,
              'toolchain_sha256':toolchain, 'compiled_closure_sha256':{v:digest(m) for v,m in manifests.items()},
              'binary_sha256':binaries, 'go_version':'1.26.11', 'goos':'linux', 'goarch':'amd64', 'cgo_enabled':0,
              'goamd64':'v1', 'gomaxprocs':2, 'gogc':100, 'gomemlimit':'off', 'cpu':2, 'count':10,
              'benchtime_ms':1000, 'profile_benchtime_ms':3000, 'rows':timings, 'counts':counts, 'profiles':profiles}
    sanitized = json.dumps(report, indent=2, allow_nan=False)+'\n'
    f = output.open('x')
    try:
        with f:
            f.write(sanitized)
    except OSError:
        output.unlink()
        raise


def validate_rows(timings, counts, profiles, lane):
    cases = {case for group in ROWS.values() for case in group}
    expected = {(case, v, pair) for case in cases for v in VARIANTS[:2] for pair in range(1, 11)}
    need(len(timings) == len(expected) == 640)
    for row in timings:
        need(row.keys() == {'case', 'variant', 'pair', 'iterations', 'ns_op', 'bytes_op', 'allocs_op'})
        need(type(row['pair']) is int and type(row['iterations']) is int and 0 < row['iterations'] <= LIMIT)
        need(type(row['ns_op']) in (int, float) and 0 < row['ns_op'] <= LIMIT and math.isfinite(row['ns_op']))
        need(all(type(row[k]) is int and 0 <= row[k] <= LIMIT for k in ('bytes_op', 'allocs_op')))
        key = (row['case'], row['variant'], row['pair'])
        need(key in expected); expected.remove(key)
    need(not expected)
    expected = {(case, v) for case in cases for v in VARIANTS[2:]}
    need(len(counts) == len(expected) == 64)
    for row in counts:
        need(row.keys() == {'case', 'variant', *COUNT_KEYS})
        key = (row['case'], row['variant'])
        need(key in expected); expected.remove(key)
        need({k:row[k] for k in COUNT_KEYS} == expected_counts(row['case']))
        need(all(type(row[k]) is int and 0 <= row[k] <= LIMIT for k in COUNT_KEYS))
    need(not expected)
    expected = {(case, v) for _, case in PROFILE_CASES for v in VARIANTS[:2]}
    need(len(profiles) == len(expected) == 10)
    for row in profiles:
        metrics = {'cpu_sample_ns', *BUCKETS, *DISPATCH}
        need(row.keys() == {'case', 'variant', *metrics})
        key = (row['case'], row['variant'])
        need(key in expected); expected.remove(key)
        need(all(type(row[k]) is int and 0 <= row[k] <= LIMIT for k in metrics))
        need(0 < row['cpu_sample_ns'] == sum(row[k] for k in BUCKETS))
        need(sum(row[k] for k in DISPATCH) <= sum(row[k] for k in BUCKETS[:4]))
    need(not expected)
    check_dispatch(profiles, lane)
