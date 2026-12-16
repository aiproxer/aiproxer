package archtest

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// Historical growth overlay inventory.
//
// Each entry freezes one owner-approved allowance: its report name, baseline
// commit, cap, accounting method, report prose, and full allowlist. The slice
// order is the report order and the claim order. Adding a feature means adding
// one entry, not another named field, measurement function, and report loop.
const (
	// SourceOwnershipGrowthBaselineSHA identifies the immutable pre-feature tree
	// used for the config-source inode ownership integration's per-file baselines.
	SourceOwnershipGrowthBaselineSHA = "09f93c1015eca50f51cba7f077f5cb0fb1a4189e"
	// SourceOwnershipOverlayMax pins measured source/publication ownership growth,
	// including the host admission attachment and #2476's 80-line local policy integration.
	// Only actual growth is credited. The crash-hunt slice adds two net lines in
	// resource_ledger.go for panic-preserving start and compile-rollback recovery.
	SourceOwnershipOverlayMax = 908

	// CredentialCompositionGrowthBaselineSHA identifies the immutable pre-task-2
	// tree used for the credential-contract composition per-file baselines.
	CredentialCompositionGrowthBaselineSHA = "70992f12f45b9f697ea9af871abe43abc28c94b3"
	// APIKeyCredentialCompositionOverlayMax ratchets composition growth
	// independently from the legacy convergence delta.
	APIKeyCredentialCompositionOverlayMax = 75

	// OpenCoreSeamGrowthBaselineSHA identifies the frozen pre-task-4.1 tree used
	// for the open-core attachment-seam per-file baselines.
	OpenCoreSeamGrowthBaselineSHA = "413c4a9a7516f07dccece56c3110510cace140b9"
	// OpenCoreSeamGrowthOverlayMax pins measured growth including #2477's
	// three-line staged ingress option, #2699's three-line remote decider
	// option, the #2744 endpoint-binding guard (+18 measured lines in
	// auth_compose.go), and #3126's decode-admission limiter wiring (+29
	// measured lines in build_observability.go), with no extra reserve.
	OpenCoreSeamGrowthOverlayMax = 172

	// OpenCoreAdminGrowthBaselineSHA identifies the frozen pre-task-4.2 tree used
	// for the open-core admin-seam per-file baselines.
	OpenCoreAdminGrowthBaselineSHA = "cbd1762ddabccfef071d60924cb98c0539228e15"
	// OpenCoreAdminGrowthOverlayMax includes the native Responses lifecycle seam
	// and the #2470 input/handler growth. The tenant admission attachment adds
	// exactly six lines to compile_generation.go and http_input.go; #2476's
	// scoped admin mounting adds eight lines. The owner-approved prefix-reuse
	// attachment adds seven lines with the current policy composition. #3046's
	// keepalive-wheel attachment adds seven lines (four in
	// compile_generation.go, three in http_input.go).
	OpenCoreAdminGrowthOverlayMax = 240

	// OpenCoreServeGrowthBaselineSHA identifies the frozen pre-C4 tree used for
	// the open-core serve per-file baselines.
	OpenCoreServeGrowthBaselineSHA = "92cba5a2203e681903db52e5dfd760dedb2ce2b1"
	// OpenCoreServeGrowthOverlayMax includes the #2470 nine-line generation-host
	// reduction. Re-pinned to the measured size.
	OpenCoreServeGrowthOverlayMax = 436

	// LiveCallManagementGrowthBaselineSHA identifies the frozen pre-#2384 tree.
	LiveCallManagementGrowthBaselineSHA = "988a68a32104ce8a8bc990f1b6731ba7bbb072ab"
	// LiveCallManagementGrowthOverlayMax includes the durable scope projection,
	// protected selected-attempt action, protected policy-management startup,
	// session projection, replica/codec, bounded watch and listener lifecycle,
	// the neutral delegated authorization seam, the contained owned block
	// controls and the deadline-accurate policy status projection, with no
	// unused reserve. The affinity registry extraction out of
	// shared_mutable.go re-pins the measured size; a further one-line
	// shrinkage in the pinned tree (already on main before Phase 10 B1-C1b)
	// re-pins it again.
	LiveCallManagementGrowthOverlayMax = 5264

	// NativeRouteDelegationBaselineSHA is the main tree this seam was cut from.
	NativeRouteDelegationBaselineSHA = "6d618aa348f51342ae46fef177bb7fcbfb52a21a"
	// NativeRouteDelegationOverlayMax is the verified net growth of the additive
	// native route-delegation seam, with no reserve.
	NativeRouteDelegationOverlayMax = 312

	// HostAdmissionGrowthBaselineSHA is the frozen pre-#2470 tree for the
	// neutral listener, HTTP control-route and public attachment seams.
	HostAdmissionGrowthBaselineSHA = "54a174fdb29c04bac850fb6c7dfbdcfba2e7e35b"
	// HostAdmissionGrowthOverlayMax is the measured net growth in previously
	// unclaimed files, including policy and authorization attachments, with no reserve.
	HostAdmissionGrowthOverlayMax = 301

	// IngressAdmissionGrowthBaselineSHA is the frozen pre-#2473 main tree.
	IngressAdmissionGrowthBaselineSHA = "569fa9f0ace8404be46c9a2189153282a414d4c1"
	// IngressAdmissionGrowthOverlayMax is the measured net growth in previously
	// unclaimed files (3 access-log, 64 HTTP contract, 48 public attachment
	// lines). #2477 adds 53 lines in the same two receipt/attachment files.
	IngressAdmissionGrowthOverlayMax = 115

	TenantTierAuthorityGrowthBaselineSHA = "d440295825d26a459f12465b0175e805f9b8bf32"
	TenantTierAuthorityGrowthOverlayMax  = 10

	// RuntimePolicyGrowthBaselineSHA freezes the pre-#2476 tree (merged #2543 and subsequent main changes).
	RuntimePolicyGrowthBaselineSHA = "d943b6513c4af5f290932c3a995f40f7ead72936"
	// RuntimePolicyGrowthOverlayMax credits only measured signed net growth in
	// the four previously unclaimed policy-publication and local-grant files.
	RuntimePolicyGrowthOverlayMax = 259

	// UsageEconomicsOverlayMax caps the extensible usage-economics reconciliation
	// growth allowance.
	UsageEconomicsOverlayMax = 1588
)

// growthAccounting selects the accounting algorithm for one growth overlay.
// Both algorithms credit measured file lines, never the cap or baseline content.
type growthAccounting int

const (
	// growthPositivePerFile credits each allowlisted file's positive delta above
	// its locked baseline. Missing or shrunken files credit zero.
	growthPositivePerFile growthAccounting = iota + 1
	// growthSignedNet credits the allowlist's net signed delta, clamped at zero.
	// A missing file contributes its full negative baseline.
	growthSignedNet
)

// growthFile is one allowlisted production file and its line count in the
// overlay's frozen baseline tree.
type growthFile struct {
	path     string
	baseline int
}

// growthOverlaySpec is one ordered entry of the historical growth inventory.
// prose is a format string whose only argument is baselineSHA; an empty prose
// emits no report paragraph.
type growthOverlaySpec struct {
	name        string
	baselineSHA string
	max         int
	accounting  growthAccounting
	prose       string
	files       []growthFile
}

// growthOverlaySpecs is the single ordered inventory of historical growth
// overlays. All files live inside the Req 11.5 convergence surfaces and outside
// every connector/path-marker overlay; both the disjointness test and the
// aggregate claim loop compare the full allowlists, not only credited files.
var growthOverlaySpecs = []growthOverlaySpec{
	{
		name:       "Usage economics",
		max:        UsageEconomicsOverlayMax,
		accounting: growthPositivePerFile,
		files: []growthFile{
			{path: "internal/infra/runtimebundle/accounting_recovery.go", baseline: 0},
			{path: "internal/infra/runtimebundle/external_billing.go", baseline: 0},
			{path: "internal/infra/runtimebundle/observation_economic_bridge.go", baseline: 0},
			{path: "internal/infra/runtimebundle/operator_reports.go", baseline: 0},
			{path: "internal/infra/runtimebundle/shadow_v2_compose.go", baseline: 0},
			{path: "pkg/aipruntime/billing.go", baseline: 0},
			{path: "internal/infra/runtimebundle/production_options.go", baseline: 80},
			{path: "internal/infra/runtimebundle/process_billing.go", baseline: 75},
		},
	},
	{
		name:        "Config-source ownership",
		baselineSHA: SourceOwnershipGrowthBaselineSHA,
		max:         SourceOwnershipOverlayMax,
		accounting:  growthPositivePerFile,
		prose:       "Config-source ownership growth uses locked per-file baselines at `%s`; only positive growth in its bounded allowlist is credited.",
		files: []growthFile{
			{path: "internal/infra/runtimebundle/bootstrap_effective.go", baseline: 95},
			{path: "internal/infra/runtimebundle/reload_host.go", baseline: 284},
			{path: "internal/infra/runtimebundle/resource_ledger.go", baseline: 424},
			{path: "internal/infra/runtimehost/attempt_gate.go", baseline: 242},
			{path: "internal/infra/runtimehost/attempt_runner.go", baseline: 380},
			{path: "internal/infra/runtimehost/coordinator.go", baseline: 292},
			{path: "internal/infra/runtimehost/manager.go", baseline: 370},
			{path: "internal/infra/runtimehost/reload_ports.go", baseline: 67},
			{path: "internal/infra/runtimehost/reload_state.go", baseline: 214},
			{path: "internal/infra/runtimehost/publication_acceptance.go", baseline: 0},
		},
	},
	{
		name:        "API-key credential composition",
		baselineSHA: CredentialCompositionGrowthBaselineSHA,
		max:         APIKeyCredentialCompositionOverlayMax,
		accounting:  growthPositivePerFile,
		prose:       "API-key credential composition growth uses locked pre-task-2 per-file baselines at `%s`; only positive growth in its bounded allowlist is credited.",
		files: []growthFile{
			{path: "internal/infra/runtimebundle/build_context.go", baseline: 34},
			{path: "internal/infra/runtimebundle/build_model.go", baseline: 278},
			{path: "internal/infra/runtimebundle/candidate_compile.go", baseline: 288},
		},
	},
	{
		name:        "Open-core seam growth",
		baselineSHA: OpenCoreSeamGrowthBaselineSHA,
		max:         OpenCoreSeamGrowthOverlayMax,
		accounting:  growthPositivePerFile,
		prose:       "Open-core seam growth uses owner-authorized locked pre-task-4.1 per-file baselines at `%s`; only positive growth in its bounded allowlist is credited.",
		files: []growthFile{
			{path: "internal/infra/runtimebundle/build_observability.go", baseline: 107},
			{path: "cmd/aipstd/wiring.go", baseline: 9},
			{path: "cmd/aipstd/command.go", baseline: 420},
			{path: "pkg/aipruntime/normalize.go", baseline: 105},
			{path: "pkg/aipruntime/options.go", baseline: 59},
			{path: "pkg/aipruntime/capabilities.go", baseline: 0},
			{path: "internal/infra/runtimebundle/auth_compose.go", baseline: 149},
		},
	},
	{
		name:        "Open-core admin seam growth",
		baselineSHA: OpenCoreAdminGrowthBaselineSHA,
		max:         OpenCoreAdminGrowthOverlayMax,
		accounting:  growthSignedNet,
		prose:       "Open-core admin seam growth uses owner-authorized locked pre-task-4.2 per-file baselines at `%s`; its net signed growth, clamped at zero, in its bounded allowlist is credited.",
		files: []growthFile{
			{path: "internal/infra/runtimebundle/admin_mounts.go", baseline: 0},
			{path: "internal/infra/runtimebundle/authority_queries.go", baseline: 0},
			{path: "internal/infra/runtimebundle/compile_generation.go", baseline: 439},
			{path: "internal/stdhttp/admin/controlplane/accounting_authority.go", baseline: 187},
			{path: "internal/stdhttp/admin/controlplane/adapt.go", baseline: 45},
			{path: "internal/stdhttp/contract/http_input.go", baseline: 250},
			{path: "internal/stdhttp/handler.go", baseline: 109},
			{path: "internal/stdhttp/mount_admin.go", baseline: 283},
			{path: "internal/stdhttp/request_plane.go", baseline: 80},
		},
	},
	{
		name:        "Open-core serve growth",
		baselineSHA: OpenCoreServeGrowthBaselineSHA,
		max:         OpenCoreServeGrowthOverlayMax,
		accounting:  growthSignedNet,
		prose:       "Open-core serve growth uses owner-authorized locked pre-C4 per-file baselines at `%s`; its net signed growth, clamped at zero, in its bounded allowlist is credited.",
		files: []growthFile{
			{path: "internal/stdhttp/generation_host.go", baseline: 202},
			{path: "pkg/aipruntime/build.go", baseline: 48},
			{path: "pkg/aipruntime/host.go", baseline: 68},
			{path: "pkg/aipruntime/serve.go", baseline: 0},
		},
	},
	{
		name:        "Live call management growth",
		baselineSHA: LiveCallManagementGrowthBaselineSHA,
		max:         LiveCallManagementGrowthOverlayMax,
		accounting:  growthSignedNet,
		prose:       "Live call management growth uses locked pre-#2384 per-file baselines at `%s`; net signed growth, clamped at zero, in its bounded allowlist is credited.",
		files: []growthFile{
			{path: "cmd/aipstd/management_server.go", baseline: 131},
			{path: "internal/infra/runtimebundle/host_queries.go", baseline: 175},
			{path: "internal/infra/runtimebundle/live_visibility.go", baseline: 0},
			{path: "internal/infra/runtimebundle/live_visibility_wire.go", baseline: 0},
			{path: "internal/stdhttp/admin/configreload/handler.go", baseline: 133},
			{path: "internal/stdhttp/admin/configreload/authorization.go", baseline: 0},
			{path: "internal/stdhttp/admin/configreload/server.go", baseline: 157},
			{path: "internal/stdhttp/admin/configreload/calls.go", baseline: 0},
			{path: "internal/stdhttp/admin/configreload/call_sessions.go", baseline: 0},
			{path: "internal/stdhttp/admin/configreload/calls_watch.go", baseline: 0},
			{path: "internal/stdhttp/admin/configreload/bulk.go", baseline: 0},
			{path: "internal/stdhttp/admin/configreload/bleg_terminate.go", baseline: 0},
			{path: "internal/stdhttp/admin/configreload/startup.go", baseline: 0},
			{path: "internal/stdhttp/admin/configreload/terminate.go", baseline: 0},
			{path: "internal/infra/runtimebundle/identity_blocks.go", baseline: 0},
			{path: "internal/infra/runtimebundle/admin_block_mutations.go", baseline: 0},
			{path: "internal/infra/runtimebundle/admin_blocks.go", baseline: 0},
			{path: "internal/stdhttp/admin/configreload/blocks.go", baseline: 0},
			{path: "internal/stdhttp/admin/configreload/blocks_termination.go", baseline: 0},
			{path: "internal/stdhttp/auth/blocks.go", baseline: 0},
			{path: "internal/infra/runtimebundle/candidate_http.go", baseline: 103},
			{path: "internal/infra/runtimebundle/host_ip_blocks.go", baseline: 0},
			{path: "internal/stdhttp/admin/configreload/ip_blocks.go", baseline: 0},
			{path: "internal/infra/runtimebundle/backend_admin.go", baseline: 0},
			{path: "internal/infra/runtimebundle/backend_overrides.go", baseline: 0},
			{path: "internal/infra/runtimebundle/shared_mutable.go", baseline: 251},
			{path: "internal/stdhttp/admin/configreload/backends.go", baseline: 0},
			{path: "internal/stdhttp/admin/configreload/backend_scopes.go", baseline: 0},
			{path: "internal/stdhttp/admin/configreload/session_blocks.go", baseline: 0},
			{path: "internal/infra/runtimebundle/host_session_blocks.go", baseline: 0},
		},
	},
	{
		name:        "Native route delegation growth",
		baselineSHA: NativeRouteDelegationBaselineSHA,
		max:         NativeRouteDelegationOverlayMax,
		accounting:  growthSignedNet,
		prose:       "Native route-delegation growth uses locked per-file baselines at `%s`; net signed growth, clamped at zero, in its bounded allowlist is credited.",
		files: []growthFile{
			{path: "internal/stdhttp/contract/native_route.go", baseline: 250},
			{path: "internal/stdhttp/mount_native.go", baseline: 67},
			{path: "internal/stdhttp/mount.go", baseline: 171},
			{path: "internal/stdhttp/auth/adapter.go", baseline: 326},
			{path: "pkg/aipruntime/native.go", baseline: 207},
		},
	},
	{
		name:        "Host admission seam growth",
		baselineSHA: HostAdmissionGrowthBaselineSHA,
		max:         HostAdmissionGrowthOverlayMax,
		accounting:  growthSignedNet,
		prose:       "Host admission seam growth uses locked pre-#2470 per-file baselines at `%s`; net signed growth, clamped at zero, in its bounded allowlist is credited.",
		files: []growthFile{
			{path: "internal/infra/runtimebundle/host_admission.go", baseline: 0},
			{path: "internal/stdhttp/admin/configreload/options.go", baseline: 152},
			{path: "internal/stdhttp/cancel.go", baseline: 96},
			{path: "internal/stdhttp/contract/host_admission.go", baseline: 0},
			{path: "internal/stdhttp/diagprotect.go", baseline: 15},
			{path: "internal/stdhttp/host_admission.go", baseline: 0},
			{path: "internal/stdhttp/mount_diagnostics.go", baseline: 138},
			{path: "pkg/aipruntime/host_admission.go", baseline: 0},
			{path: "pkg/aipruntime/hostadmission/contract.go", baseline: 0},
		},
	},
	{
		name:        "Ingress admission seam growth",
		baselineSHA: IngressAdmissionGrowthBaselineSHA,
		max:         IngressAdmissionGrowthOverlayMax,
		accounting:  growthSignedNet,
		prose:       "Ingress admission seam growth uses locked pre-#2473 per-file baselines at `%s`; net signed growth, clamped at zero, in its bounded allowlist is credited.",
		files: []growthFile{
			{path: "internal/stdhttp/accesslog.go", baseline: 49},
			{path: "internal/stdhttp/contract/ingress_admission.go", baseline: 0},
			{path: "pkg/aipruntime/ingress_admission.go", baseline: 0},
		},
	},
	{
		name:        "Tenant tier authority composition growth",
		baselineSHA: TenantTierAuthorityGrowthBaselineSHA,
		max:         TenantTierAuthorityGrowthOverlayMax,
		accounting:  growthSignedNet,
		prose:       "Tenant tier authority composition growth uses the locked pre-#2474 baseline at `%s`; only actual generation compiler growth is credited.",
		files:       []growthFile{{path: "internal/infra/runtimebundle/generation_compile.go", baseline: 134}},
	},
	{
		name:        "Runtime policy seam growth",
		baselineSHA: RuntimePolicyGrowthBaselineSHA,
		max:         RuntimePolicyGrowthOverlayMax,
		accounting:  growthSignedNet,
		prose:       "Runtime policy seam growth uses locked pre-#2476 per-file baselines at `%s`; net signed growth, clamped at zero, in its bounded allowlist is credited.",
		files: []growthFile{
			{path: "internal/infra/runtimehost/local_policy.go", baseline: 0},
			{path: "internal/infra/runtimehost/observability.go", baseline: 344},
			{path: "internal/stdhttp/admin/configreload/browser_guard.go", baseline: 42},
			{path: "internal/stdhttp/auth/local_key_grant.go", baseline: 0},
		},
	},
}

// measureGrowthOverlay measures one inventory entry. Both accounting methods
// skip files already claimed by another overlay, so the aggregate subtraction
// never double counts; the disjointness test compares the full allowlists.
func measureGrowthOverlay(root string, exclude map[string]struct{}, spec growthOverlaySpec) (OverlayMeasurement, error) {
	m := OverlayMeasurement{Name: spec.name, Max: spec.max}
	switch spec.accounting {
	case growthPositivePerFile:
		for _, f := range spec.files {
			if _, skip := exclude[f.path]; skip {
				continue
			}
			n, err := countTreeFileLines(filepath.Join(root, filepath.FromSlash(f.path)))
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return OverlayMeasurement{}, err
			}
			if credit := n - f.baseline; credit > 0 {
				m.Lines += credit
				m.Files = append(m.Files, f.path)
			}
		}
	case growthSignedNet:
		net := 0
		var credited []string
		for _, f := range spec.files {
			if _, skip := exclude[f.path]; skip {
				continue
			}
			n, err := countTreeFileLines(filepath.Join(root, filepath.FromSlash(f.path)))
			if err != nil {
				if os.IsNotExist(err) {
					n = 0
				} else {
					return OverlayMeasurement{}, err
				}
			}
			delta := n - f.baseline
			net += delta
			if delta > 0 {
				credited = append(credited, f.path)
			}
		}
		if net > 0 {
			m.Lines = net
			m.Files = credited
		}
	default:
		return OverlayMeasurement{}, fmt.Errorf("growth overlay %q: unknown accounting method %d", spec.name, spec.accounting)
	}
	sort.Strings(m.Files)
	m.Pass = m.Lines <= m.Max
	return m, nil
}
