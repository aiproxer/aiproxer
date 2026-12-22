# Path Virtualization V2 — Design Addendum

This addendum defines the V2 contract for B-leg path virtualization, superseding the archived V1 specification on alias format, tag derivation, surface selection, and prose handling. The archived spec remains untouched as historical record.

**Status:** design contract only — the V2 behavior below is not yet implemented. Slice 0 (this addendum and the tokenizer corpus) lands first; the lexical core, the universal-rewrite and streaming-expansion surfaces, and the Slice 2b removal of V1 machinery land in later slices, with live-tokenizer and lab validation in Slice 4. Names such as `VirtualizeText`, `ExpandText`, `ScanReservedAliasAny`, `MinV2CharMargin`, `MaxMappingSetRoots`, and the `additional_roots` configuration further down are to-be-implemented contract terms, not current code.

## Why V2 replaces V1

1. **V1 is token-negative on common roots.** The V1 alias (`/.__aip_v1__/w_<20 base32>`) is 36 characters in its POSIX form (37 for UNC, 38 for Windows drive, 42–43 for the extended flavors) and embeds random base32 text that tokenizes poorly. On `/home/developer/work/repos/go-llm-interactive-proxy`, V1 adds 6 tokens per occurrence in `o200k_base` and 8 tokens in `cl100k_base`.
2. **Partial per-tool selection creates two model-visible dialects.** Built-in profiles, schema inference, JSON Pointers, and opaque-result modes leave shell, patch, search, and unprofiled tools uncovered, forcing the model to guess which tool uses aliases and which uses real paths.
3. **Most path occurrences live outside `file_path` fields.** Shell commands, search/listing/test/compiler output, instructions, and assistant history carry far more root repetitions than tool path arguments alone.

## Alias Format and Derivation

Every flavor uses one reserved segment consisting of `.aip` followed by exactly 7 ASCII decimal digits:

| Flavor | Alias root | Tokens (`o200k_base` / `cl100k_base`) |
|---|---|---:|
| POSIX | `/.aip1234567/` | 7 / 7 |
| Windows drive | `C:\.aip1234567\` | 9 / 9 |
| Windows UNC | `\\.aip1234567\` | 7 / 7 |
| Windows extended drive | `\\?\C:\.aip1234567\` | 11 / 11 |
| Windows extended UNC | `\\?\UNC\.aip1234567\` | 10 / 10 |

Derivation is stateless, deterministic, and performs no filesystem I/O:

```text
digest = SHA-256("aip:path-virtualization:v2" || NUL || flavorID || NUL || canonicalRootIdentity)
tag    = uint64be(digest[0:8]) mod 10_000_000, formatted as %07d
```

`flavorID` is the decimal `PathFlavor` value from the production V1 derivation (`1` POSIX, `2` Windows drive, `3` Windows UNC, `4` Windows extended drive, `5` Windows extended UNC), and `canonicalRootIdentity` is the production V1 identity (`canonicalRootIdentity` in `internal/plugins/features/pathvirtualization/mapping.go`): POSIX preserves case and drops trailing `/` (a bare `/` root keeps it); Windows maps `/` to `\`, folds ASCII case only (non-ASCII bytes unchanged), and drops trailing `\` above the spelled volume — for drive flavors the volume includes the separator after the drive colon, for UNC it ends at the share. The corpus test pins both derivations with golden aliases for one root per flavor.

- **Threat model (supersedes V1 96-bit claims):** The 7-digit tag provides deployment-local accidental-collision protection (10,000,000 values; 10⁻⁷ pairwise collision probability for a root change inside one conversation). It is **not** a credential, secrecy boundary, or cryptographic authenticity claim.
- **Digit-width context:** Because BPE chunks digits in groups of three (`/.|a|ip|555|555|5|/`), 6 digits cost 6 tokens, while 7, 8, and 9 digits all cost 7 tokens identically. `/.aip<7digits>/` is the selected contract.
- **V1 compatibility:** Outbound emission is V2-only. Inbound expansion continues to recognize well-formed V1 aliases (`/.__aip_v1__/w_<20>`) and expands them only when flavor, drive, and V1 tag match a root's V1 derivation. Outbound rewriting normalizes current-workspace V1 occurrences to V2. Neither V1 nor V2 aliases are ever rebound across workspaces.

## Baseline Tokenizer Measurements

Reproducible via `go test -v -count=1 -run TestPathVirtualization ./internal/infra/tokenizers/tiktoken/` (`internal/infra/tokenizers/tiktoken/path_virtualization_corpus_test.go`). Feature packages under `internal/plugins/features/pathvirtualization/` cannot import `github.com/tiktoken-go/tokenizer` (enforced by `TestPathVirtualizationFeatureDoesNotDependOnTokenizerLibraries` in `internal/archtest/import_boundaries_test.go`).

- **Zero variance across sampled tags:** Across the same 256 sampled 7-digit tags per encoding in `{"path":"/.aip<7dig>/branches/main/AGENTS.md"}`, token count is exact: `18` tokens in `o200k_base` and `17` tokens in `cl100k_base` (variance 0).
- **Measurement basis:** counts measure decoded string content in JSON-shaped contexts (the canonical leaves a tokenizer counter sees), not serialized wire bytes with JSON escapes.
- **Per-occurrence savings** (positive = fewer tokens, `o200k_base / cl100k_base`):

| Root | Chars | Alias chars | Engage (`+18`) | V1 path | V2 path | V2 bash (2 occ) |
|---|---:|---:|---|---:|---:|---:|
| `/home/u/proj` | 12 | 13 | false | −17 / −17 | −2 / −2 | −2 / −2 |
| `/home/dev/app/my-project` | 24 | 13 | false | −15 / −15 | −1 / −1 | 0 / 0 |
| `/Users/example/src/my-cool-repo` | 31 | 13 | true | −12 / −13 | **+2 / +2** | **+6 / +6** |
| `/home/developer/work/repos/go-llm-interactive-proxy` | 51 | 13 | true | **−6 / −8** | **+7 / +6** | **+16 / +14** |
| `…/worktrees/fix/pathvirt-fix` | 78 | 13 | true | +2 / −1 | **+15 / +13** | **+32 / +28** |
| Deep CI/monorepo worktree | 115 | 13 | true | +9 / +9 | **+22 / +22** | **+46 / +46** |
| `C:\dev\p` | 8 | 15 | false | −19 / −18 | −3 / −3 | −6 / −6 |
| `C:\Users\example\source\repos\go-llm-interactive-proxy` | 54 | 15 | true | −7 / −8 | **+10 / +9** | **+20 / +18** |
| `\\fileserver\team\source\repos\go-llm-interactive-proxy` | 55 | 14 | true | −5 / −6 | **+12 / +11** | **+22 / +20** |
| `\\?\C:\Users\example\source\repos\go-llm-interactive-proxy` | 58 | 19 | true | −5 / −7 | **+10 / +9** | **+20 / +18** |
| `\\?\UNC\fileserver\team\source\repos\go-llm-interactive-proxy` | 61 | 20 | true | −5 / −7 | **+12 / +11** | **+24 / +22** |

### Margin finding: adversarial dictionary-word POSIX roots

Stress-testing common English-word roots at and above the `+18` char margin found:

| Root | Chars | Margin | V2 path (`o200k` / `cl100k`) | V2 bash (2 occ) |
|---|---:|---:|---:|---:|
| `/home/user/codes/projects/sample` | 32 | 19 | 0 / 0 | +2 / +2 |
| `/opt/work/app/service/code/main` | 31 | 18 | 0 / 0 | +2 / +2 |
| `/home/admin/Documents/work/code` | 31 | 18 | −1 / −1 | 0 / 0 |
| `/home/user/workspace/project/app/1` | 34 | 21 | +2 / +1 | +6 / +4 |
| `/home/users/documents/projects/service` | 38 | 25 | 0 / −1 | +2 / 0 |
| `/home/developer/documents/projects/service` | 42 | 29 | +1 / 0 | +4 / +2 |
| `/Users/developer/Documents/engineering/platform` | 47 | 34 | +1 / +1 | +4 / +4 |
| `C:\Users\admin\source\repos\codes` | 33 | 18 | +3 / +2 | +6 / +4 |
| `\\server\share\home\user\project` | 32 | 18 | +4 / +4 | +6 / +6 |
| `\\?\C:\Users\admin\source\repos\codes` | 37 | 18 | +3 / +2 | +6 / +4 |
| `\\?\UNC\server\share\home\user\project` | 38 | 18 | +4 / +4 | +8 / +8 |

Long dictionary words compress to ~6–7 chars per token, so no single small char margin can guarantee strict positivity for every synthetic English-word POSIX root without skipping realistic 31–45 char hyphenated repo roots. V2 will ship with `MinV2CharMargin = 18` (token-positive on every realistic repo/worktree/Windows/UNC root tested, and neutral-to-positive even in multi-occurrence shell strings on 31-char dictionary roots). Exact per-root tokenizer gating (counting tokens once per root outside the feature package) is a potential follow-up if pure-dictionary POSIX roots matter in practice. Anthropic token counting requires the live/API tokenizer and is verified during Slice 4 lab validation.

## Tool-Agnostic Transformation Contract

- **Outbound (A-leg to B-leg):** Apply one bounded, linear lexical pass (`VirtualizeText`) to `Call.Instructions`, message items (user and assistant text parts), every tool-call argument JSON string leaf (byte-spliced, plus raw custom payloads), and every tool-result structured JSON string leaf, inline text part, and text blob — regardless of tool name or schema. Leave `ItemKindReasoning` (and signatures), `ItemKindCompaction` opaque payloads, binary/media blobs, and machine metadata untouched.
- **Inbound tool calls (B-leg to A-leg):** Run completed-call expansion (`ExpandText` with fail-closed policy) on every tool call before tool policies/reactors. Current-workspace V2 and compatible legacy V1 aliases expand everywhere; malformed, wrong-flavor, wrong-drive, collision-ambiguous, or wrong-workspace reserved aliases fail closed. Unparseable JSON is scanned with `ScanReservedAliasAny` (literal + `\uXXXX` projection).
- **Streaming assistant prose:** Expand current-workspace aliases in client-facing text deltas using a bounded sliding holdback window (`<= MaxV2AliasRootLen - 1`) flushed before non-text boundaries and terminal events. Wrong-tag aliases in prose pass through unchanged with bounded telemetry. Reasoning deltas are never touched.
- **Removed V1 machinery:** Exact-name tool profiles, built-in Cursor tables, schema inference, JSON Pointer selectors, call-ID correlation for result policy, and opaque-result modes are removed in Slice 2b.

## Locked Decisions

1. **Char-margin gate:** `len(realRoot) >= len(virtualRoot) + 18` AND `len(matchableRoot(realRoot)) >= len(virtualRoot) + 18` (`MinV2CharMargin = 18`), with the dictionary-word caveat above recorded.
2. **Shell-unsafe root rejection:** Reject roots containing ASCII whitespace (` `, `\t`, `\r`, `\n`, `\v`, `\f`) or shell metacharacters (`'`, `"`, `` ` ``, `$`, `;`, `&`, `|`, `(`, `)`, `<`, `>`, `*`, `?`, `[`, `]`, `!`, `#`, `{`, `}`, `~`, `^`) in `parsed.Rest` and UNC server/share components. Do **not** check the fixed Windows extended prefix `\\?\`, so its `?` never rejects valid extended roots.
3. **Bounded static multi-root set:** `MappingSet` holds at most `MaxMappingSetRoots = 8` distinct roots (input count checked before dedup), matched longest-prefix-first. Active distinct roots colliding on `(Flavor, V2Tag)` are both disabled (`tag_collision`) and fail closed inbound. Operator configuration exposes `additional_roots`.
4. **Bare-root trailing-separator rule:** Child paths preserve every suffix byte after the consumed boundary separator. Bare roots followed by a safe delimiter or EOF preserve trailing-separator fidelity (no trailing separator invented on expansion when the source text had none); standalone `VirtualizePath` keeps `VirtualRoot` ending in the flavor separator and `joinRootSuffix` empty-suffix semantics.
5. **Default mandatory buffering bound:** Remains `toolcall.DefaultMandatoryMaxArgsBytes` (1 MiB, operator-configurable up to `aipapi.MaxEventDeltaBytes`), validated against large content-bearing tool calls during Slice 4 lab validation.

## Superseded Archived V1 Requirements

| Archived V1 Requirement | V2 Replacement |
|---|---|
| 1.5, 1.10 (96-bit SHA-256 base32 tag, `.__aip_v1__`) | `/.aip<7digits>/` deterministic tag; deployment-local accidental-collision model; V1 read-only compat |
| 2.1–2.7, 3.1–3.8 (per-tool profiles, schema inference, opaque modes, prose untouched) | Universal lexical virtualization across instructions, messages, all tool calls, and all tool results; reasoning untouched |
| 4.9 (never expand aliases inside content/patch/script) | Expand current-workspace aliases everywhere inside completed tool calls; fail closed on invalid/stale reserved aliases |
| 7.4 (fixed V1 contract, `tool_profiles`/`path_keys`/`schema_inference` config) | Fixed V2 contract (no marker/version override); config narrowed to `enabled`, `mode`, `mandatory_max_args_bytes`, `additional_roots`, `expand_response_text` |

## Deferred

- Runtime per-root tokenizer-based engagement gating for pure-dictionary POSIX roots.
- Live Anthropic tokenizer verification and end-to-end cache-hit / alias-leak lab validation (Slice 4).
- Dynamic root discovery, session dictionaries, per-file shortcuts, and relative-path rewriting (explicitly out of scope).
