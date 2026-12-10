package archtest

import (
	"bufio"
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestShrinkage_LiveCallManagementPinnedAndDisjoint(t *testing.T) {
	if LiveCallManagementGrowthBaselineSHA != "988a68a32104ce8a8bc990f1b6731ba7bbb072ab" || LiveCallManagementGrowthOverlayMax != 5367 {
		t.Fatal("live-call management baseline/cap drift")
	}
	want := []growthFile{{"cmd/aipstd/management_server.go", 131}, {"internal/infra/runtimebundle/host_queries.go", 175}, {"internal/infra/runtimebundle/live_visibility.go", 0}, {"internal/infra/runtimebundle/live_visibility_wire.go", 0}, {"internal/stdhttp/admin/configreload/handler.go", 133}, {"internal/stdhttp/admin/configreload/authorization.go", 0}, {"internal/stdhttp/admin/configreload/server.go", 157}, {"internal/stdhttp/admin/configreload/calls.go", 0}, {"internal/stdhttp/admin/configreload/call_sessions.go", 0}, {"internal/stdhttp/admin/configreload/calls_watch.go", 0}, {"internal/stdhttp/admin/configreload/bulk.go", 0}, {"internal/stdhttp/admin/configreload/bleg_terminate.go", 0}, {"internal/stdhttp/admin/configreload/startup.go", 0}, {"internal/stdhttp/admin/configreload/terminate.go", 0}, {"internal/infra/runtimebundle/identity_blocks.go", 0}, {"internal/infra/runtimebundle/admin_block_mutations.go", 0}, {"internal/infra/runtimebundle/admin_blocks.go", 0}, {"internal/stdhttp/admin/configreload/blocks.go", 0}, {"internal/stdhttp/admin/configreload/blocks_termination.go", 0}, {"internal/stdhttp/auth/blocks.go", 0}, {"internal/infra/runtimebundle/candidate_http.go", 103}, {"internal/infra/runtimebundle/host_ip_blocks.go", 0}, {"internal/stdhttp/admin/configreload/ip_blocks.go", 0}, {"internal/infra/runtimebundle/backend_admin.go", 0}, {"internal/infra/runtimebundle/backend_overrides.go", 0}, {"internal/infra/runtimebundle/shared_mutable.go", 251}, {"internal/stdhttp/admin/configreload/backends.go", 0}, {"internal/stdhttp/admin/configreload/backend_scopes.go", 0}, {"internal/stdhttp/admin/configreload/session_blocks.go", 0}, {"internal/infra/runtimebundle/host_session_blocks.go", 0}}
	spec := growthSpec(t, "Live call management growth")
	if !reflect.DeepEqual(want, spec.files) {
		t.Fatal("live-call management allowlist drift")
	}
	root := repoRoot(t)
	m, err := MeasureRuntimeConvergenceShrinkage(root)
	if err != nil {
		t.Fatal(err)
	}
	claimed := claimedFilesExcept(m, "Live call management growth")
	for _, f := range spec.files {
		if owner := claimed[f.path]; owner != "" {
			t.Fatalf("overlap %s with %s", f.path, owner)
		}
		inSurface := false
		for _, s := range RuntimeConvergenceAffectedSurfaces {
			inSurface = inSurface || strings.HasPrefix(f.path, s.Tree+"/")
		}
		if !inSurface {
			t.Fatalf("unscanned allowance %s", f.path)
		}
	}
	direct := measuredGrowthOverlay(t, root, "Live call management growth", nil)
	measured := overlayByName(t, m, "Live call management growth")
	if !openCoreSeamOverlayEqual(measured, direct) || direct.Lines != LiveCallManagementGrowthOverlayMax {
		t.Fatalf("live call allowance drift: measured %+v, aggregate %+v", direct, measured)
	}
	t.Run("pinned-baseline", func(t *testing.T) {
		skipMissingPublicBaseline(t, root, LiveCallManagementGrowthBaselineSHA)
		baseline, err := loadGitCommitFSContext(t.Context(), root, LiveCallManagementGrowthBaselineSHA+"^0")
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range spec.files {
			src, err := baseline.ReadFile(f.path)
			if f.baseline == 0 {
				if err == nil {
					t.Fatalf("new file %s existed at baseline", f.path)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			scanner := bufio.NewScanner(bytes.NewReader(src))
			lines := 0
			for scanner.Scan() {
				lines++
			}
			if err := scanner.Err(); err != nil {
				t.Fatal(err)
			}
			if lines != f.baseline {
				t.Fatalf("%s baseline %d != %d", f.path, lines, f.baseline)
			}
		}
	})
}
