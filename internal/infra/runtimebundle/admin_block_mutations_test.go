package runtimebundle

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/config"
	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/infra/adminblocks"
	"github.com/aiproxer/aiproxer/internal/infra/db"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	management "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	stdauth "github.com/aiproxer/aiproxer/internal/stdhttp/auth"
	geoipingress "github.com/aiproxer/aiproxer/internal/stdhttp/geoip"
	"github.com/aiproxer/aiproxer/internal/stdhttp/selfdefense"
	"github.com/aiproxer/aiproxer/internal/testkit"
	sdkmanagement "github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
	"github.com/uptrace/bun"
)

type identityRepository struct {
	put           func(context.Context, string, adminblocks.Rule, time.Time) (adminblocks.Snapshot, error)
	del           func(context.Context, string, adminblocks.Kind, string, scope.Qualifier, time.Time) (adminblocks.DeleteResult, error)
	writes, reads int
}

func (s *identityRepository) Put(ctx context.Context, scope string, rule adminblocks.Rule, now time.Time) (adminblocks.Snapshot, error) {
	s.writes++
	return s.put(ctx, scope, rule, now)
}

func (s *identityRepository) Delete(ctx context.Context, sharing string, kind adminblocks.Kind, key string, now time.Time) (adminblocks.DeleteResult, error) {
	return s.DeleteQualified(ctx, sharing, kind, key, scope.Qualifier{}, now)
}

func (s *identityRepository) DeleteQualified(ctx context.Context, sharing string, kind adminblocks.Kind, key string, qualifier scope.Qualifier, now time.Time) (adminblocks.DeleteResult, error) {
	s.writes++
	return s.del(ctx, sharing, kind, key, qualifier, now)
}

func (s *identityRepository) Snapshot(context.Context, string, adminblocks.Kind, time.Time) (adminblocks.Snapshot, error) {
	s.reads++
	return adminblocks.Snapshot{}, errors.New("unexpected admission read")
}

func (s *identityRepository) Revisions(context.Context, string) (map[adminblocks.Kind]int64, error) {
	s.reads++
	return nil, errors.New("unexpected admission read")
}

type adminLogCapture struct {
	mu      sync.Mutex
	buffer  bytes.Buffer
	changed chan struct{}
}

func (l *adminLogCapture) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := l.buffer.Write(p)
	select {
	case l.changed <- struct{}{}:
	default:
	}
	return n, err
}

func (l *adminLogCapture) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buffer.String()
}

func awaitAdminState(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-deadline.C:
			t.Fatal("admin state did not converge within two seconds")
		case <-tick.C:
		}
	}
}

func adminProcess(ctx context.Context, t *testing.T, path string, log *slog.Logger) *ProcessServices {
	t.Helper()
	cfg := &config.Config{
		Routing:     config.RoutingConfig{MaxAttempts: 3},
		Continuity:  config.ContinuityConfig{Store: "sqlite", SQLitePath: path},
		AdminBlocks: &config.AdminBlocksConfig{Scope: "fleet"},
	}
	ps, err := NewProcessServices(ctx, ProcessServicesInput{Cfg: cfg, Log: log, Opts: &BuildOptions{PluginRegistry: pluginreg.NewRegistry()}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := ps.Close(); err != nil {
			t.Error(err)
		}
	})
	return ps
}

func TestAdminBlockRuntime_RestartHydratesAllOwnersAndConvergesAfterStartupContextEnds(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped in short mode (slow); run without -short for full coverage")
	}
	t.Parallel()
	path := filepath.Join(t.TempDir(), "continuity.db")
	first := adminProcess(t.Context(), t, path, testkit.DiscardLogger())
	host := &Host{process: first}
	key := coreauth.BlockKey{Kind: coreauth.CredentialBlock, ID: "credential-one"}
	prefix := netip.MustParsePrefix("192.0.2.0/24")
	if _, err := host.PutIdentityBlock(t.Context(), key, "provided", time.Minute); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []coreauth.BlockKind{"tenant", "department"} {
		if _, err := host.PutIdentityBlock(t.Context(), coreauth.BlockKey{Kind: kind, ID: "org-one"}, "provided", time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := host.PutIPBlock(t.Context(), prefix, 0, "provided"); err != nil {
		t.Fatal(err)
	}
	live := first.ALegLifecycle.StartObservedALeg("session", true, leglifecycle.LiveFacts{})
	if _, err := host.TerminateSession(t.Context(), "session", "", 0); err != nil {
		t.Fatal(err)
	}
	live.End()
	expiry := first.IdentityBlocks.List()[0].ExpiresAt
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	startup, cancel := context.WithCancel(t.Context())
	second := adminProcess(startup, t, path, testkit.DiscardLogger())
	cancel()
	if !second.IdentityBlocks.Refused(scope.PrincipalScopeView{CredentialID: scope.Known("credential-one")}) || !second.IPBlocks.Denied(netip.MustParseAddr("192.0.2.7")) || !second.ALegLifecycle.SessionBlocked("session") || !second.IdentityBlocks.List()[0].ExpiresAt.Equal(*expiry) {
		t.Fatal("startup returned before exact three-kind hydration")
	}
	if !second.IdentityBlocks.Refused(scope.PrincipalScopeView{TenantID: scope.Known("org-one")}) || !second.IdentityBlocks.Refused(scope.PrincipalScopeView{DepartmentID: scope.Known("org-one")}) || len(second.IdentityBlocks.List()) != 3 {
		t.Fatal("startup lost organizational identity kinds")
	}
	if second.AdminBlocks.identity != second.IdentityBlocks || second.AdminBlocks.address != second.IPBlocks || second.AdminBlocks.session != second.ALegLifecycle {
		t.Fatal("runtime bound shadow admission owners")
	}
	third := adminProcess(t.Context(), t, path, testkit.DiscardLogger())
	sibling := third.ALegLifecycle.StartObservedALeg("new-session", true, leglifecycle.LiveFacts{})
	defer sibling.End()
	host = &Host{process: second}
	if _, err := host.PutIdentityBlock(t.Context(), coreauth.BlockKey{Kind: coreauth.PrincipalBlock, ID: "alice"}, "", 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := host.DeleteIPBlock(t.Context(), prefix); err != nil {
		t.Fatal(err)
	}
	live = second.ALegLifecycle.StartObservedALeg("new-session", true, leglifecycle.LiveFacts{})
	defer live.End()
	if _, err := host.TerminateSession(t.Context(), "new-session", "", 0); err != nil {
		t.Fatal(err)
	}
	awaitAdminState(t, func() bool {
		return len(third.IdentityBlocks.List()) == 4 && !third.IPBlocks.Denied(netip.MustParseAddr("192.0.2.7")) && third.ALegLifecycle.SessionBlocked("new-session")
	})
	if sibling.Err() != nil {
		t.Fatal("propagation canceled a remote running call")
	}
	// This direction specifically requires the worker whose startup context ended.
	other := &Host{process: third}
	if _, err := other.DeleteIdentityBlock(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	awaitAdminState(t, func() bool { return len(second.IdentityBlocks.List()) == 3 })
	db := borrowContinuityDB(second.Continuity)
	if err := second.AdminBlocks.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.PingContext(t.Context()); err != nil {
		t.Fatalf("block runtime closed borrowed database: %v", err)
	}
}

func TestAdminBlockRuntime_OutageRetainsStateAndLogsBoundedRecovery(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped in short mode (slow); run without -short for full coverage")
	}
	t.Parallel()
	logs := &adminLogCapture{changed: make(chan struct{}, 20)}
	ps := adminProcess(t.Context(), t, filepath.Join(t.TempDir(), "continuity.db"), slog.New(slog.NewTextHandler(logs, nil)))
	host := &Host{process: ps}
	key := coreauth.BlockKey{Kind: coreauth.PrincipalBlock, ID: "alice"}
	if _, err := host.PutIdentityBlock(t.Context(), key, "provided", 0); err != nil {
		t.Fatal(err)
	}
	db := borrowContinuityDB(ps.Continuity)
	if _, err := db.ExecContext(t.Context(), "ALTER TABLE admin_block_rules RENAME TO outage_rules"); err != nil {
		t.Fatal(err)
	}
	awaitAdminState(t, func() bool { return strings.Contains(logs.text(), "convergence degraded") })
	if _, err := host.PutIdentityBlock(t.Context(), coreauth.BlockKey{Kind: coreauth.PrincipalBlock, ID: "bob"}, "private-note", 0); !errors.Is(err, coreauth.ErrBlockUnavailable) || len(ps.IdentityBlocks.List()) != 1 {
		t.Fatalf("outage silently downgraded: %v %v", err, ps.IdentityBlocks.List())
	}
	if _, err := db.ExecContext(t.Context(), "ALTER TABLE outage_rules RENAME TO admin_block_rules"); err != nil {
		t.Fatal(err)
	}
	awaitAdminState(t, func() bool { return strings.Contains(logs.text(), "convergence recovered") })
	if text := logs.text(); strings.Count(text, "convergence degraded") != 1 || strings.Count(text, "convergence recovered") != 1 || strings.Contains(text, "outage_rules") || strings.Contains(text, "private-note") {
		t.Fatalf("unsafe or unbounded degradation logging: %s", text)
	}
}

func TestAdminBlockRuntime_LocalWarningAndConfiguredFailures(t *testing.T) {
	t.Parallel()
	logs := &adminLogCapture{changed: make(chan struct{}, 20)}
	cfg := &config.Config{Routing: config.RoutingConfig{MaxAttempts: 3}, Continuity: config.ContinuityConfig{InMemory: true}}
	makeProcess := func() (*ProcessServices, error) {
		return NewProcessServices(t.Context(), ProcessServicesInput{Cfg: cfg, Log: slog.New(slog.NewTextHandler(logs, nil)), Opts: &BuildOptions{PluginRegistry: pluginreg.NewRegistry()}})
	}
	ps, err := makeProcess()
	if err != nil {
		t.Fatal(err)
	}
	if ps.AdminBlocks != nil || strings.Count(logs.text(), "durability not configured") != 1 {
		t.Fatalf("local warning/binding: %s", logs.text())
	}
	if _, err := (&Host{process: ps}).PutIdentityBlock(t.Context(), coreauth.BlockKey{Kind: coreauth.PrincipalBlock, ID: "local"}, "", 0); err != nil {
		t.Fatal(err)
	}
	if err := ps.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.AdminBlocks = &config.AdminBlocksConfig{Scope: "fleet"}
	if ps, err := makeProcess(); err == nil {
		_ = ps.Close()
		t.Fatal("configured memory persistence did not fail")
	}
	cfg.Continuity = config.ContinuityConfig{Store: "sqlite", SQLitePath: t.TempDir()}
	if ps, err := makeProcess(); err == nil {
		_ = ps.Close()
		t.Fatal("failed continuity open silently fell back")
	}
	path := filepath.Join(t.TempDir(), "bad-schema.db")
	seed := adminProcess(t.Context(), t, path, testkit.DiscardLogger())
	database := borrowContinuityDB(seed.Continuity)
	if _, err := database.ExecContext(t.Context(), "ALTER TABLE admin_block_rules RENAME TO broken_rules"); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.Continuity.SQLitePath = path
	if ps, err := makeProcess(); err == nil {
		_ = ps.Close()
		t.Fatal("missing migrated schema did not fail startup")
	}
	path = filepath.Join(t.TempDir(), "bad-rule.db")
	seed = adminProcess(t.Context(), t, path, testkit.DiscardLogger())
	database = borrowContinuityDB(seed.Continuity)
	if _, err := (&Host{process: seed}).PutIdentityBlock(t.Context(), coreauth.BlockKey{Kind: coreauth.PrincipalBlock, ID: "alice"}, "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(t.Context(), "UPDATE admin_block_rules SET rule_key='invalid' WHERE kind='identity'"); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.Continuity.SQLitePath = path
	if ps, err := makeProcess(); err == nil {
		_ = ps.Close()
		t.Fatal("failed hydration silently served empty state")
	}
}

func TestAdminBlockMutation_UnavailableAuditsNeverClaimRejectionOrLeakDetails(t *testing.T) {
	logs := &adminLogCapture{changed: make(chan struct{}, 20)}
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prior) })
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	live := c.StartObservedALeg("session", true, leglifecycle.LiveFacts{})
	defer live.End()
	set := coreauth.NewBlockSet(nil, nil)
	repo := &identityRepository{
		put: func(context.Context, string, adminblocks.Rule, time.Time) (adminblocks.Snapshot, error) {
			return adminblocks.Snapshot{}, errors.New("private SQL credential")
		},
		del: func(context.Context, string, adminblocks.Kind, string, scope.Qualifier, time.Time) (adminblocks.DeleteResult, error) {
			return adminblocks.DeleteResult{}, context.DeadlineExceeded
		},
	}
	host := &Host{process: &ProcessServices{IdentityBlocks: set, ALegLifecycle: c, AdminBlocks: &adminBlockMutations{repository: repo, scope: "fleet", identity: set}}}
	const bearer = "admin-unavailable-secret"
	handler, err := management.NewHandler(management.Options{Address: "127.0.0.1:0", AuthMode: management.AuthModeBearer, BearerToken: bearer}, host)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPut, "/blocks/principals/alice", `{"kind":"principal","reason":"private-note"}`},
		{http.MethodPut, "/blocks/principals/org", `{"kind":"tenant","reason":"private-note"}`},
		{http.MethodPut, "/blocks/principals/org", `{"kind":"department","reason":"private-note"}`},
		{http.MethodDelete, "/blocks/principals/alice?kind=principal", ""},
		{http.MethodPost, "/calls/session/terminate", `{"block_session":true,"reason":"private-note"}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		handler.Mux().ServeHTTP(rec, req)
		if rec.Code != 503 || strings.TrimSpace(rec.Body.String()) != `{"category":"admin-state-unavailable"}` {
			t.Fatalf("unavailable wire: %d %s", rec.Code, rec.Body)
		}
	}
	if text := logs.text(); strings.Count(text, "unavailable-or-unknown") != 5 || strings.Contains(text, "rejected") || strings.Contains(text, "private") || strings.Contains(text, bearer) {
		t.Fatalf("misleading or unsafe audit: %s", text)
	}
	if live.Err() != nil || c.SessionBlocked("session") || len(set.List()) != 0 {
		t.Fatal("unavailable mutation changed local enforcement or canceled work")
	}
}

func TestAdminBlockRuntime_PostgresPreparationUsesCappedAdminOrReadOnlyBorrow(t *testing.T) {
	originalOpen, originalClose := openPostgresBun, closePostgresBun
	t.Cleanup(func() { openPostgresBun, closePostgresBun = originalOpen, originalClose })
	seed := adminProcess(t.Context(), t, filepath.Join(t.TempDir(), "continuity.db"), testkit.DiscardLogger())
	for _, tc := range []struct {
		mode   config.DatabaseConnectionMode
		schema config.DatabaseSchemaMode
		admin  int
	}{
		{config.DatabaseConnectionModeDirect, config.DatabaseSchemaModeAutoMigrate, 1},
		{config.DatabaseConnectionModeDirect, config.DatabaseSchemaModeVerifyOnly, 0},
		{config.DatabaseConnectionModeTransactionPool, config.DatabaseSchemaModeAutoMigrate, 0},
		{config.DatabaseConnectionModeTransactionPool, config.DatabaseSchemaModeVerifyOnly, 0},
	} {
		opens, closes := 0, 0
		openPostgresBun = func(_ context.Context, dsn string, pool db.PoolSettings) (*bun.DB, error) {
			opens++
			if dsn != "postgres://admin/test" || pool.MaxOpenConns != 1 || pool.MaxIdleConns != 1 {
				t.Fatalf("uncapped or wrong admin handle: %s %+v", dsn, pool)
			}
			return openMemoryBun(t), nil
		}
		closePostgresBun = func(database *bun.DB) error {
			closes++
			if err := adminblocks.VerifySchema(t.Context(), database); err != nil {
				t.Fatalf("admin helper did not migrate A: %v", err)
			}
			return database.Close()
		}
		ps := &ProcessServices{
			cfg:        &config.Config{AdminBlocks: &config.AdminBlocksConfig{Scope: "fleet"}, Continuity: config.ContinuityConfig{Store: "postgres", PostgresDSN: "postgres://admin/test"}, Database: config.DatabaseConfig{ConnectionMode: tc.mode, SchemaMode: tc.schema}},
			Continuity: seed.Continuity, IdentityBlocks: seed.IdentityBlocks, IPBlocks: seed.IPBlocks, ALegLifecycle: seed.ALegLifecycle, Logger: testkit.DiscardLogger(),
		}
		var closer func() error
		if err := configureAdminBlocks(t.Context(), ps, func(c func() error) { closer = c }); err != nil {
			t.Fatal(err)
		}
		if err := closer(); err != nil {
			t.Fatal(err)
		}
		if opens != tc.admin || closes != tc.admin {
			t.Fatalf("mode=%s schema=%s opens=%d closes=%d", tc.mode, tc.schema, opens, closes)
		}
	}
}

type stalledAdminRead struct {
	enabled                    atomic.Bool
	entered, canceled, release chan struct{}
	exited                     atomic.Bool
}

func (h *stalledAdminRead) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if h.enabled.Load() && strings.Contains(event.Query, "SELECT v.revision") {
		close(h.entered)
		<-ctx.Done()
		close(h.canceled)
		<-h.release
		h.exited.Store(true)
	}
	return ctx
}
func (*stalledAdminRead) AfterQuery(context.Context, *bun.QueryEvent) {}

func TestAdminBlockRuntime_RollbackCancelsAndJoinsWorkerBeforeProvider(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped in short mode (slow); run without -short for full coverage")
	}
	t.Parallel()
	seed := adminProcess(t.Context(), t, filepath.Join(t.TempDir(), "continuity.db"), testkit.DiscardLogger())
	if err := seed.AdminBlocks.Close(); err != nil {
		t.Fatal(err)
	}
	hook := &stalledAdminRead{entered: make(chan struct{}), canceled: make(chan struct{}), release: make(chan struct{})}
	database := borrowContinuityDB(seed.Continuity)
	database.AddQueryHook(hook)
	ps := &ProcessServices{cfg: seed.cfg, Continuity: seed.Continuity, IdentityBlocks: seed.IdentityBlocks, IPBlocks: seed.IPBlocks, ALegLifecycle: seed.ALegLifecycle, Logger: seed.Logger}
	var closers []func() error
	provider := make(chan error, 1)
	closers = append(closers, func() error {
		if !hook.exited.Load() {
			provider <- errors.New("provider closed before worker read joined")
		} else {
			provider <- nil
		}
		return nil
	})
	if err := configureAdminBlocks(t.Context(), ps, func(c func() error) { closers = append(closers, c) }); err != nil {
		t.Fatal(err)
	}
	hook.enabled.Store(true)
	select {
	case <-hook.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("worker never read")
	}
	rollback := make(chan error, 1)
	later := errors.New("later construction failed")
	go func() { rollback <- withDisposedClosers(later, closers) }()
	select {
	case <-hook.canceled:
	case <-time.After(time.Second):
		t.Fatal("worker context not canceled during rollback")
	}
	select {
	case err := <-provider:
		close(hook.release)
		t.Fatalf("provider teardown escaped join: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(hook.release)
	if err := <-provider; err != nil {
		t.Fatal(err)
	}
	if err := <-rollback; !errors.Is(err, later) {
		t.Fatalf("lost construction failure: %v", err)
	}
	if _, err := ps.AdminBlocks.begin(); err == nil {
		t.Fatal("rollback left management admission open")
	}
	if err := database.PingContext(t.Context()); err != nil {
		t.Fatal("borrowed handle was closed by block runtime")
	}
}

func TestAdminBlockRuntime_CloseJoinsAdmittedCommitBeforeBorrowedStoreClose(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	set := coreauth.NewBlockSet(nil, nil)
	repo := &identityRepository{put: func(_ context.Context, _ string, rule adminblocks.Rule, _ time.Time) (adminblocks.Snapshot, error) {
		close(entered)
		<-release
		return adminblocks.Snapshot{Kind: adminblocks.Identity, Revision: 1, Rules: []adminblocks.Rule{rule}}, nil
	}}
	b := &adminBlockMutations{repository: repo, scope: "fleet", identity: set}
	providerClosed := make(chan struct{})
	ps := &ProcessServices{IdentityBlocks: set, AdminBlocks: b, closers: []func() error{
		func() error { close(providerClosed); return nil }, b.Close,
	}}
	host := &Host{process: ps}
	key := coreauth.BlockKey{Kind: coreauth.PrincipalBlock, ID: "alice"}
	committed := make(chan error, 1)
	go func() { _, err := host.PutIdentityBlock(t.Context(), key, "", 0); committed <- err }()
	<-entered
	closed := make(chan error, 1)
	go func() { closed <- ps.Close() }()
	awaitAdminState(t, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.closing })
	if _, err := host.PutIdentityBlock(t.Context(), key, "", 0); !errors.Is(err, coreauth.ErrBlockUnavailable) {
		t.Fatalf("shutdown admitted mutation: %v", err)
	}
	select {
	case <-providerClosed:
		t.Fatal("provider closed under admitted commit")
	default:
	}
	close(release)
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if len(set.List()) != 1 || repo.writes != 1 {
		t.Fatal("admitted commit was abandoned")
	}
	select {
	case <-providerClosed:
	default:
		t.Fatal("provider never closed")
	}
	if err := ps.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSessionMutation_DelayedDeletionCannotEraseNewerReblock(t *testing.T) {
	t.Parallel()
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	repo := &identityRepository{del: func(context.Context, string, adminblocks.Kind, string, scope.Qualifier, time.Time) (adminblocks.DeleteResult, error) {
		if err := c.ApplySessionSnapshot(3, []leglifecycle.SessionBlock{{ALegID: "session", Reason: "provided"}}); err != nil {
			return adminblocks.DeleteResult{}, err
		}
		return adminblocks.DeleteResult{Found: true, Snapshot: adminblocks.Snapshot{Kind: adminblocks.Session, Revision: 2}}, nil
	}}
	host := &Host{process: &ProcessServices{ALegLifecycle: c, AdminBlocks: &adminBlockMutations{repository: repo, scope: "fleet"}}}
	if found, err := host.DeleteSessionBlock(t.Context(), "session"); err != nil || !found || !c.SessionBlocked("session") {
		t.Fatalf("stale removal erased reblock: %v %v", found, err)
	}
	repo.del = func(context.Context, string, adminblocks.Kind, string, scope.Qualifier, time.Time) (adminblocks.DeleteResult, error) {
		return adminblocks.DeleteResult{Snapshot: adminblocks.Snapshot{Kind: adminblocks.Session, Revision: 4}}, nil
	}
	if found, err := host.DeleteSessionBlock(t.Context(), "session"); err != nil || found || c.SessionBlocked("session") {
		t.Fatalf("absent deletion failed snapshot apply: %v %v", found, err)
	}
	repo.del = func(context.Context, string, adminblocks.Kind, string, scope.Qualifier, time.Time) (adminblocks.DeleteResult, error) {
		return adminblocks.DeleteResult{}, context.DeadlineExceeded
	}
	const bearer = "admin-session-test-secret"
	handler, err := management.NewHandler(management.Options{Address: "127.0.0.1:0", AuthMode: management.AuthModeBearer, BearerToken: bearer}, host)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodDelete, "/blocks/sessions/session", nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	handler.Mux().ServeHTTP(rec, req)
	if rec.Code != 503 || strings.TrimSpace(rec.Body.String()) != `{"category":"admin-state-unavailable"}` {
		t.Fatalf("delete unavailable: %d %s", rec.Code, rec.Body)
	}
}

func TestSessionMutation_CanceledCompetingReservationDoesNotWriteOrLeak(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
		live := c.StartObservedALeg("session", true, leglifecycle.LiveFacts{})
		defer live.End()
		entered, release := make(chan struct{}), make(chan struct{})
		repo := &identityRepository{put: func(context.Context, string, adminblocks.Rule, time.Time) (adminblocks.Snapshot, error) {
			close(entered)
			<-release
			return adminblocks.Snapshot{}, context.DeadlineExceeded
		}}
		host := &Host{process: &ProcessServices{ALegLifecycle: c, AdminBlocks: &adminBlockMutations{repository: repo, scope: "fleet"}}}
		done := make(chan error, 1)
		go func() { _, err := host.TerminateSession(t.Context(), "session", "", 0); done <- err }()
		<-entered
		ctx, cancel := context.WithCancel(t.Context())
		competing := make(chan error, 1)
		go func() { _, err := host.TerminateSession(ctx, "session", "", 0); competing <- err }()
		synctest.Wait()
		if repo.writes != 1 {
			t.Fatal("competing reservation entered SQL")
		}
		cancel()
		if err := <-competing; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled competing operation: %v", err)
		}
		close(release)
		if err := <-done; !errors.Is(err, leglifecycle.ErrSessionBlockUnavailable) {
			t.Fatal(err)
		}
		repo.put = func(_ context.Context, _ string, rule adminblocks.Rule, _ time.Time) (adminblocks.Snapshot, error) {
			return adminblocks.Snapshot{Kind: adminblocks.Session, Revision: 1, Rules: []adminblocks.Rule{rule}}, nil
		}
		if result, err := host.TerminateSession(t.Context(), "session", "", 0); err != nil || result.Scopes != 1 || repo.writes != 2 {
			t.Fatalf("released token unusable: %+v %v writes=%d", result, err, repo.writes)
		}
	})
}

type lostBlockAcknowledgement struct{ adminblocks.Repository }

func (r lostBlockAcknowledgement) Put(ctx context.Context, sharing string, rule adminblocks.Rule, now time.Time) (adminblocks.Snapshot, error) {
	if _, err := r.Repository.Put(ctx, sharing, rule, now); err != nil {
		return adminblocks.Snapshot{}, err
	}
	return adminblocks.Snapshot{}, adminblocks.ErrUnavailable
}

func TestSessionMutation_UnknownCommittedOutcomeReconcilesWithoutReplayingCancellation(t *testing.T) {
	t.Parallel()
	ps := adminProcess(t.Context(), t, filepath.Join(t.TempDir(), "continuity.db"), testkit.DiscardLogger())
	if err := ps.AdminBlocks.Close(); err != nil {
		t.Fatal(err)
	}
	b := &adminBlockMutations{
		repository: lostBlockAcknowledgement{ps.AdminBlocks.repository}, scope: "fleet",
		identity: ps.IdentityBlocks, address: ps.IPBlocks, session: ps.ALegLifecycle,
	}
	host := &Host{process: &ProcessServices{IdentityBlocks: ps.IdentityBlocks, IPBlocks: ps.IPBlocks, ALegLifecycle: ps.ALegLifecycle, AdminBlocks: b}}
	live := ps.ALegLifecycle.StartObservedALeg("session", true, leglifecycle.LiveFacts{})
	defer live.End()
	if result, err := host.TerminateSession(t.Context(), "session", "", 0); !errors.Is(err, leglifecycle.ErrSessionBlockUnavailable) || result.Scopes != 0 || live.Err() != nil || ps.ALegLifecycle.SessionBlocked("session") {
		t.Fatalf("unknown commit acted accepted: %+v %v", result, err)
	}
	if err := b.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !ps.ALegLifecycle.SessionBlocked("session") || live.Err() != nil {
		t.Fatal("reconciliation lost committed block or replayed cancellation")
	}
}

func TestSessionMutation_DurableFailureNeverCancelsOrFallsBack(t *testing.T) {
	t.Parallel()
	for _, failure := range []error{errors.New("rollback"), context.DeadlineExceeded} {
		c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
		live := c.StartObservedALeg("session", true, leglifecycle.LiveFacts{})
		repo := &identityRepository{put: func(context.Context, string, adminblocks.Rule, time.Time) (adminblocks.Snapshot, error) {
			return adminblocks.Snapshot{}, failure
		}}
		host := &Host{process: &ProcessServices{ALegLifecycle: c, AdminBlocks: &adminBlockMutations{repository: repo, scope: "fleet"}}}
		result, err := host.TerminateSession(t.Context(), "session", "secret", time.Minute)
		if err == nil || result.Scopes != 0 || live.Err() != nil || c.SessionBlocked("session") || repo.writes != 1 {
			t.Fatalf("failed commit canceled or fell back: result=%+v err=%v live=%v blocked=%v writes=%d", result, err, live.Err(), c.SessionBlocked("session"), repo.writes)
		}
		live.End()
	}
}

func TestSessionMutation_CommitExcludesNoLifecycleLocksAndWithdrawsRegisteredFirst(t *testing.T) {
	t.Parallel()
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	live := c.StartObservedALeg("session", true, leglifecycle.LiveFacts{})
	defer live.End()
	entered, release := make(chan struct{}), make(chan struct{})
	repo := &identityRepository{put: func(_ context.Context, sharing string, rule adminblocks.Rule, now time.Time) (adminblocks.Snapshot, error) {
		if sharing != "fleet" || rule.Key != "session" || rule.Kind != adminblocks.Session || rule.Reason != "provided" || rule.ExpiresAt.Before(now.Add(59*time.Second)) || rule.ExpiresAt.After(now.Add(time.Minute)) {
			return adminblocks.Snapshot{}, errors.New("invalid session commit")
		}
		close(entered)
		<-release
		return adminblocks.Snapshot{Kind: adminblocks.Session, Revision: 1, Rules: []adminblocks.Rule{rule}}, nil
	}}
	host := &Host{process: &ProcessServices{ALegLifecycle: c, AdminBlocks: &adminBlockMutations{repository: repo, scope: "fleet"}}}
	done := make(chan error, 1)
	go func() {
		result, err := host.TerminateSession(t.Context(), "session", "raw secret", time.Minute)
		if err == nil && result.Scopes != 2 {
			err = fmt.Errorf("accepted scopes=%d", result.Scopes)
		}
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("no durable commit: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("commit not entered")
	}
	if live.Err() != nil || c.SessionBlocked("session") {
		t.Fatal("withdrawal before commit")
	}
	launchProgress := make(chan error, 1)
	go func() {
		_, permit, err := live.BeginBLegLaunch(t.Context(), "while-committing")
		if err == nil {
			permit.Abort()
		}
		launchProgress <- err
	}()
	select {
	case err := <-launchProgress:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		close(release)
		t.Fatal("accepted A-leg mutex held during SQL")
	}
	progress := make(chan *leglifecycle.ALeg, 1)
	go func() { progress <- c.StartObservedALeg("session", true, leglifecycle.LiveFacts{}) }()
	var registered *leglifecycle.ALeg
	select {
	case registered = <-progress:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("registration blocked behind SQL")
	}
	defer registered.End()
	unrelated := c.StartObservedALeg("other", true, leglifecycle.LiveFacts{})
	defer unrelated.End()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !errors.Is(live.Err(), leglifecycle.ErrOperatorTerminated) || !errors.Is(registered.Err(), leglifecycle.ErrOperatorTerminated) || unrelated.Err() != nil || !c.SessionBlocked("session") || c.StartObservedALeg("session", true, leglifecycle.LiveFacts{}) != nil {
		t.Fatal("commit/apply/withdrawal/admission ordering broken")
	}
	if repo.reads != 0 {
		t.Fatal("admission read the repository")
	}
}

func TestSessionMutation_MissingDoesNotWriteAndNaturalCompletionRemainsAccepted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		turn       bool
		local      bool
		wantScopes int
	}{
		{name: "shared ordinary A-leg", wantScopes: 1},
		{name: "separate turns", turn: true, wantScopes: 2},
		{name: "local streams", local: true, wantScopes: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
			var end []func()
			for range 2 {
				if tc.local {
					live := c.ObserveLocalCall("session", leglifecycle.LiveFacts{})
					end = append(end, func() { live.End() })
				} else {
					live := c.StartObservedALeg("session", tc.turn, leglifecycle.LiveFacts{})
					end = append(end, live.End)
				}
			}
			repo := &identityRepository{put: func(_ context.Context, _ string, rule adminblocks.Rule, _ time.Time) (adminblocks.Snapshot, error) {
				for _, finish := range end {
					finish()
				}
				return adminblocks.Snapshot{Kind: adminblocks.Session, Revision: 1, Rules: []adminblocks.Rule{rule}}, nil
			}}
			host := &Host{process: &ProcessServices{ALegLifecycle: c, AdminBlocks: &adminBlockMutations{repository: repo, scope: "fleet"}}}
			result, err := host.TerminateSession(t.Context(), "missing", "", 0)
			if err != nil || result.Scopes != 0 || repo.writes != 0 || c.SessionBlocked("missing") {
				t.Fatalf("missing wrote a rule: %+v %v", result, err)
			}
			result, err = host.TerminateSession(t.Context(), "session", "", 0)
			if err != nil || result.Scopes != tc.wantScopes || len(result.ALegIDs) != 1 || result.ALegIDs[0] != "session" || repo.writes != 1 || !c.SessionBlocked("session") || len(c.Snapshot()) != 0 {
				t.Fatalf("accepted target scope count changed: %+v %v writes=%d", result, err, repo.writes)
			}
		})
	}
}

func TestIdentityMutation_SQLiteQualifiedOwnersSurviveRefreshRestartAndExactDelete(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "continuity.db")
	ps := adminProcess(t.Context(), t, path, testkit.DiscardLogger())
	host := &Host{process: ps}
	a := scope.Qualifier{Tenant: scope.Known("tenant-a")}
	b := scope.Qualifier{Tenant: scope.Known("tenant-b")}
	owners := []scope.Qualifier{a, b, {Tenant: a.Tenant, Department: scope.Known("shared")}, {Tenant: b.Tenant, Department: scope.Known("shared")}, {}}
	var want []coreauth.BlockRule
	for _, kind := range []coreauth.BlockKind{coreauth.PrincipalBlock, coreauth.CredentialBlock, coreauth.DepartmentBlock} {
		for i, q := range owners {
			key := coreauth.BlockKey{Kind: kind, ID: "shared", Qualifier: q}
			rule, err := host.PutIdentityBlock(t.Context(), key, "owned", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, rule)
			if i == 0 {
				view := scope.PrincipalScopeView{TenantID: b.Tenant}
				switch kind {
				case coreauth.PrincipalBlock:
					view.PrincipalID = scope.Known("shared")
				case coreauth.CredentialBlock:
					view.CredentialID = scope.Known("shared")
				case coreauth.DepartmentBlock:
					view.DepartmentID = scope.Known("shared")
				}
				if ps.IdentityBlocks.Refused(view) {
					t.Fatal("Host broadened tenant-a rule into global during snapshot conversion")
				}
				view.TenantID = a.Tenant
				if !ps.IdentityBlocks.Refused(view) {
					t.Fatal("Host lost qualified own-tenant admission")
				}
			}
		}
	}
	if len(ps.IdentityBlocks.List()) != 15 {
		t.Fatalf("Host lost overlapping owner keys: %+v", ps.IdentityBlocks.List())
	}
	second := adminProcess(t.Context(), t, path, testkit.DiscardLogger())
	if !reflect.DeepEqual(ps.IdentityBlocks.List(), second.IdentityBlocks.List()) {
		t.Fatal("reopen lost qualification or absolute expiry")
	}
	for _, rule := range want {
		found, err := host.DeleteIdentityBlock(t.Context(), rule.BlockKey)
		if err != nil || !found {
			t.Fatalf("qualified exact deletion failed: %v %v key=%+v", found, err, rule.BlockKey)
		}
		found, err = host.DeleteIdentityBlock(t.Context(), rule.BlockKey)
		if err != nil || found {
			t.Fatalf("qualified deletion touched another owner: %v %v", found, err)
		}
		if err := second.AdminBlocks.refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(ps.IdentityBlocks.List(), second.IdentityBlocks.List()) {
			t.Fatal("refresh lost complete qualified snapshot")
		}
	}
	if len(second.IdentityBlocks.List()) != 0 {
		t.Fatal("exact deletion left qualified rules behind")
	}
}

func TestAdminBlockSnapshots_UnsupportedQualificationCannotInstallGlobalRules(t *testing.T) {
	t.Parallel()
	qualifier := scope.Qualifier{Tenant: scope.Known("tenant-a")}
	b := &adminBlockMutations{address: coregeoip.NewIPBlocks(time.Now)}
	address := adminblocks.Snapshot{Kind: adminblocks.Address, Revision: 1, Rules: []adminblocks.Rule{{Kind: adminblocks.Address, Key: "192.0.2.0/24", Qualifier: qualifier}}}
	if err := b.applyAddressSnapshot(address); err == nil || b.address.Denied(netip.MustParseAddr("192.0.2.1")) {
		t.Fatal("unsupported qualified address snapshot installed globally")
	}
	session := adminblocks.Snapshot{Kind: adminblocks.Session, Revision: 1, Rules: []adminblocks.Rule{{Kind: adminblocks.Session, Key: "shared", Qualifier: scope.Qualifier{Tenant: scope.Known("")}}}}
	if blocks, err := sessionSnapshot(session); err == nil || len(blocks) != 0 {
		t.Fatal("invalid qualified session snapshot converted globally")
	}
}

func TestIdentityMutation_UnknownCommitRefreshNeverReplaysLiveWithdrawal(t *testing.T) {
	t.Parallel()
	ps := adminProcess(t.Context(), t, filepath.Join(t.TempDir(), "continuity.db"), testkit.DiscardLogger())
	if err := ps.AdminBlocks.Close(); err != nil {
		t.Fatal(err)
	}
	binding := &adminBlockMutations{repository: lostBlockAcknowledgement{ps.AdminBlocks.repository}, scope: "fleet", identity: ps.IdentityBlocks, address: ps.IPBlocks, session: ps.ALegLifecycle}
	host := &Host{process: &ProcessServices{IdentityBlocks: ps.IdentityBlocks, ALegLifecycle: ps.ALegLifecycle, AdminBlocks: binding}}
	live := ps.ALegLifecycle.StartObservedALeg("org-live", true, leglifecycle.LiveFacts{Tenant: "org", Department: "org"})
	defer live.End()
	qualifier := scope.Qualifier{Tenant: scope.Known("org"), Department: scope.Known("org")}
	for i, kind := range []coreauth.BlockKind{coreauth.PrincipalBlock, coreauth.CredentialBlock, coreauth.TenantBlock, coreauth.DepartmentBlock} {
		if _, err := host.PutIdentityBlock(t.Context(), coreauth.BlockKey{Kind: kind, ID: "org", Qualifier: qualifier}, "", time.Minute); !errors.Is(err, coreauth.ErrBlockUnavailable) || len(ps.IdentityBlocks.List()) != i || live.Err() != nil {
			t.Fatalf("unknown commit fell back: kind=%s err=%v rules=%v live=%v", kind, err, ps.IdentityBlocks.List(), live.Err())
		}
		if err := binding.refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		view := scope.PrincipalScopeView{PrincipalID: scope.Known("org"), CredentialID: scope.Known("org"), TenantID: qualifier.Tenant, DepartmentID: qualifier.Department}
		if len(ps.IdentityBlocks.List()) != i+1 || live.Err() != nil || !ps.IdentityBlocks.Refused(view) {
			t.Fatal("refresh lost durable rule or replayed live cancellation")
		}
		view.TenantID = scope.Known("foreign")
		if ps.IdentityBlocks.Refused(view) {
			t.Fatal("unknown-commit refresh lost qualified ownership")
		}
	}
}

type blockTestAuthorizer func(sdkmanagement.Operation) (sdkmanagement.Grant, error)

func (a blockTestAuthorizer) Authorize(_ *http.Request, op sdkmanagement.Operation) (sdkmanagement.Grant, error) {
	return a(op)
}

func TestIdentityMutation_OrganizationalCommitBeforeLiveWithdrawal(t *testing.T) {
	t.Parallel()
	for _, qualifier := range []scope.Qualifier{{}, {Tenant: scope.Known("org")}} {
		for _, kind := range []coreauth.BlockKind{"tenant", "department"} {
			for _, outcome := range []string{"committed", "failed", "unknown"} {
				t.Run(qualifier.Tenant.String()+"/"+string(kind)+"/"+outcome, func(t *testing.T) {
					set := coreauth.NewBlockSet(nil, nil)
					c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
					target := c.StartObservedALeg("shared", false, leglifecycle.LiveFacts{Tenant: "org", Department: "org", TenantKnown: true, DepartmentKnown: true})
					sibling := c.StartObservedALeg("shared", false, leglifecycle.LiveFacts{Tenant: "other", Department: "other", TenantKnown: true, DepartmentKnown: true})
					crossTenant := c.StartObservedALeg("cross-tenant", false, leglifecycle.LiveFacts{Tenant: "other", Department: "org", TenantKnown: true, DepartmentKnown: true})
					defer target.End()
					defer sibling.End()
					defer crossTenant.End()
					var committed adminblocks.Snapshot
					repo := &identityRepository{put: func(_ context.Context, sharing string, rule adminblocks.Rule, now time.Time) (adminblocks.Snapshot, error) {
						if sharing != "fleet" || rule.Key != string(kind)+"/org" || rule.Qualifier != qualifier || !rule.ExpiresAt.Equal(now.Add(time.Minute)) || len(set.List()) != 0 || target.Err() != nil || crossTenant.Err() != nil {
							t.Fatal("wrong key/deadline or local apply/kill preceded commit")
						}
						committed = adminblocks.Snapshot{Kind: adminblocks.Identity, Revision: 2, Rules: []adminblocks.Rule{rule, {Kind: adminblocks.Identity, Key: "credential/org"}}}
						switch outcome {
						case "failed":
							return adminblocks.Snapshot{}, errors.New("private SQL connection detail")
						case "unknown":
							return committed, context.DeadlineExceeded
						default:
							return committed, nil
						}
					}}
					binding := &adminBlockMutations{repository: repo, scope: "fleet", identity: set}
					host := &Host{process: &ProcessServices{IdentityBlocks: set, ALegLifecycle: c, AdminBlocks: binding}}
					const bearer = "management-secret-abc123"
					opts := management.Options{Address: "127.0.0.1:0", AuthMode: management.AuthModeBearer, BearerToken: bearer}
					if qualifier.Tenant.IsKnown() {
						opts.Authorizer = blockTestAuthorizer(func(sdkmanagement.Operation) (sdkmanagement.Grant, error) {
							return sdkmanagement.Grant{Actor: "org-ops", Scope: qualifier}, nil
						})
					}
					h, err := management.NewHandler(opts, host)
					if err != nil {
						t.Fatal(err)
					}
					req := httptest.NewRequest(http.MethodPut, "/blocks/principals/org", strings.NewReader(`{"kind":"`+string(kind)+`","ttl":"1m","terminate_live":true}`))
					req.Header.Set("Authorization", "Bearer "+bearer)
					w := httptest.NewRecorder()
					h.Mux().ServeHTTP(w, req)
					if repo.writes != 1 {
						t.Fatalf("writes=%d: %d %s", repo.writes, w.Code, w.Body)
					}
					if outcome != "committed" {
						if w.Code != 503 || strings.TrimSpace(w.Body.String()) != `{"category":"admin-state-unavailable"}` || len(set.List()) != 0 || target.Err() != nil || crossTenant.Err() != nil {
							t.Fatalf("failed/unknown commit fell back or killed: %d %s", w.Code, w.Body)
						}
						if outcome == "failed" {
							return
						}
						if err := binding.applyIdentitySnapshot(committed); err != nil {
							t.Fatal(err)
						}
						if target.Err() != nil || crossTenant.Err() != nil {
							t.Fatal("snapshot reconciliation replayed cancellation")
						}
					} else if w.Code != 200 || !strings.Contains(w.Body.String(), `"outcome":"installed"`) || !errors.Is(target.Err(), leglifecycle.ErrOperatorTerminated) || (crossTenant.Err() != nil) != (kind == "department" && qualifier == (scope.Qualifier{})) {
						t.Fatalf("live selection: %d %s target=%v cross-tenant=%v", w.Code, w.Body, target.Err(), crossTenant.Err())
					}
					view := scope.PrincipalScopeView{TenantID: scope.Known("org"), DepartmentID: scope.Known("org")}
					ctx := httpauth.WithScope(t.Context(), view)
					next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
					w = httptest.NewRecorder()
					stdauth.BlockAdmission(set, nil, next).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx))
					if w.Code != 403 || sibling.Err() != nil || repo.reads != 0 || repo.writes != 1 || len(set.List()) != 2 || !set.Refused(scope.PrincipalScopeView{CredentialID: scope.Known("org")}) {
						t.Fatalf("snapshot/ingress/isolation: status=%d reads=%d writes=%d rules=%v sibling=%v", w.Code, repo.reads, repo.writes, set.List(), sibling.Err())
					}
				})
			}
		}
	}
}

func TestIdentityMutation_CommittedWholeSnapshotAndReadFreeAdmission(t *testing.T) {
	t.Parallel()
	set := coreauth.NewBlockSet(nil, nil)
	repo := &identityRepository{}
	host := &Host{process: &ProcessServices{IdentityBlocks: set, AdminBlocks: &adminBlockMutations{repository: repo, scope: "fleet-a", identity: set}}}
	const body = `{"kind":"principal","reason":"provided","ttl":"1m"}`
	const path = "/blocks/principals/alice"
	const bearer = "management-secret-abc123"
	handler, err := management.NewHandler(management.Options{Address: "127.0.0.1:0", AuthMode: management.AuthModeBearer, BearerToken: bearer}, host)
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		handler.Mux().ServeHTTP(w, r)
		return w
	}
	var committed adminblocks.Rule
	var revision int64
	repo.put = func(ctx context.Context, sharing string, rule adminblocks.Rule, now time.Time) (adminblocks.Snapshot, error) {
		deadline, ok := ctx.Deadline()
		if !ok || deadline.After(time.Now().Add(2*time.Second)) || sharing != "fleet-a" || rule.Kind != adminblocks.Identity || rule.Key != "principal/alice" || rule.Reason != "provided" || !rule.ExpiresAt.Equal(now.Add(time.Minute)) {
			t.Fatalf("invalid durable input: scope=%s rule=%+v deadline=%v", sharing, rule, deadline)
		}
		if revision == 0 && len(set.List()) != 0 {
			t.Fatal("local mutation preceded commit")
		}
		committed = rule
		revision++
		return adminblocks.Snapshot{Kind: adminblocks.Identity, Revision: revision, Rules: []adminblocks.Rule{rule, {Kind: adminblocks.Identity, Key: "credential/other"}}}, nil
	}
	for range 2 {
		w := call(http.MethodPut, path, body)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"kind":"principal","id":"alice","reason":"provided","expires_at":`) || w.Header().Get("Cache-Control") != "no-store" || len(set.List()) != 2 {
			t.Fatalf("put: %d %s local=%v", w.Code, w.Body.String(), set.List())
		}
	}
	if !set.List()[1].ExpiresAt.Equal(committed.ExpiresAt) {
		t.Fatal("commit deadline changed")
	}
	before := repo.writes
	for _, tc := range []struct {
		principal, credential string
		want                  int
	}{
		{"alice", "sibling", 403}, {"bob", "other", 403}, {"other", "sibling", 204},
	} {
		view := scope.PrincipalScopeView{PrincipalID: scope.Known(tc.principal), CredentialID: scope.Known(tc.credential)}
		ctx := httpauth.WithScope(t.Context(), view)
		next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
		w := httptest.NewRecorder()
		stdauth.BlockAdmission(set, nil, next).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx))
		if w.Code != tc.want || coreauth.BlockedAdmission(coreauth.WithBlockAdmission(ctx, set, view)) != (tc.want == 403) {
			t.Fatalf("admission: %d want %d", w.Code, tc.want)
		}
	}
	if repo.reads != 0 || repo.writes != before {
		t.Fatalf("admission store calls: reads=%d writes=%d", repo.reads, repo.writes)
	}
	repo.del = func(_ context.Context, sharing string, kind adminblocks.Kind, key string, _ scope.Qualifier, _ time.Time) (adminblocks.DeleteResult, error) {
		if sharing != "fleet-a" || kind != adminblocks.Identity || key != "principal/alice" {
			t.Fatalf("delete target %s %s %s", sharing, kind, key)
		}
		return adminblocks.DeleteResult{Snapshot: adminblocks.Snapshot{Kind: adminblocks.Identity, Revision: 3}}, nil
	}
	w := call(http.MethodDelete, path+"?kind=principal", "")
	if w.Code != 404 || strings.TrimSpace(w.Body.String()) != `{"category":"block-not-found"}` || len(set.List()) != 0 {
		t.Fatalf("absent delete failed to reconcile: %d %s %v", w.Code, w.Body.String(), set.List())
	}
	repo.del = func(context.Context, string, adminblocks.Kind, string, scope.Qualifier, time.Time) (adminblocks.DeleteResult, error) {
		return adminblocks.DeleteResult{Found: true, Snapshot: adminblocks.Snapshot{Kind: adminblocks.Identity, Revision: 4, Rules: []adminblocks.Rule{{Kind: adminblocks.Identity, Key: "credential/alice"}}}}, nil
	}
	w = call(http.MethodDelete, path+"?kind=principal", "")
	if w.Code != 204 || w.Body.Len() != 0 || !set.Refused(scope.PrincipalScopeView{CredentialID: scope.Known("alice")}) {
		t.Fatalf("durable found ignored or credential removed: %d %s %v", w.Code, w.Body.String(), set.List())
	}
}

func TestIdentityMutation_DelayedDeleteAndStalePutCannotEraseNewerReblock(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind coreauth.BlockKind
		view scope.PrincipalScopeView
	}{
		{coreauth.CredentialBlock, scope.PrincipalScopeView{CredentialID: scope.Known("key-one")}},
		{"tenant", scope.PrincipalScopeView{TenantID: scope.Known("key-one")}},
		{"department", scope.PrincipalScopeView{DepartmentID: scope.Known("key-one")}},
	} {
		for _, q := range []scope.Qualifier{{}, {Tenant: scope.Known("key-one"), Department: scope.Known("key-one")}} {
			view := tc.view
			if q != (scope.Qualifier{}) {
				view.TenantID, view.DepartmentID = q.Tenant, q.Department
			}
			t.Run(string(tc.kind)+"/"+q.Tenant.Value, func(t *testing.T) { testIdentityMutationStaleResponses(t, tc.kind, view, q) })
		}
	}
}

func testIdentityMutationStaleResponses(t *testing.T, kind coreauth.BlockKind, view scope.PrincipalScopeView, qualifier scope.Qualifier) {
	set := coreauth.NewBlockSet(nil, nil)
	repo := &identityRepository{}
	binding := &adminBlockMutations{repository: repo, scope: "fleet-a", identity: set}
	host := &Host{process: &ProcessServices{IdentityBlocks: set, AdminBlocks: binding}}
	key := coreauth.BlockKey{Kind: kind, ID: "key-one", Qualifier: qualifier}
	stored := adminblocks.Rule{Kind: adminblocks.Identity, Key: string(kind) + "/key-one", Qualifier: qualifier, Reason: "newer"}
	repo.put = func(_ context.Context, _ string, rule adminblocks.Rule, _ time.Time) (adminblocks.Snapshot, error) {
		return adminblocks.Snapshot{Kind: adminblocks.Identity, Revision: 4, Rules: []adminblocks.Rule{rule}}, nil
	}
	for _, found := range []bool{false, true} {
		repo.del = func(_ context.Context, _ string, _ adminblocks.Kind, _ string, q scope.Qualifier, _ time.Time) (adminblocks.DeleteResult, error) {
			if q != qualifier {
				t.Fatalf("delete lost qualification: got %+v want %+v", q, qualifier)
			}
			// Simulate a later commit applied before the delayed delete response arrives.
			if _, err := host.PutIdentityBlock(t.Context(), key, "newer", 0); err != nil {
				t.Fatal(err)
			}
			return adminblocks.DeleteResult{Snapshot: adminblocks.Snapshot{Kind: adminblocks.Identity, Revision: 3}, Found: found}, nil
		}
		got, err := host.DeleteIdentityBlock(t.Context(), key)
		if err != nil || got != found || !set.Refused(view) {
			t.Fatalf("delayed delete: found=%v err=%v rules=%v", got, err, set.List())
		}
	}
	repo.put = func(context.Context, string, adminblocks.Rule, time.Time) (adminblocks.Snapshot, error) {
		return adminblocks.Snapshot{Kind: adminblocks.Identity, Revision: 2}, nil
	}
	if _, err := host.PutIdentityBlock(t.Context(), key, "older", 0); err != nil {
		t.Fatal(err)
	}
	if got := set.List(); len(got) != 1 || got[0].Reason != stored.Reason {
		t.Fatalf("stale put changed newest snapshot: %v", got)
	}
}

func TestIdentityMutation_UnavailableAndGuardsPreserveStateAndLiveWork(t *testing.T) {
	t.Parallel()
	set := coreauth.NewBlockSet(nil, nil)
	key := coreauth.BlockKey{Kind: coreauth.PrincipalBlock, ID: "alice"}
	if _, err := set.Put(key, "last-known", 0); err != nil {
		t.Fatal(err)
	}
	before := set.List()
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	live := coord.StartObservedALeg("live", true, leglifecycle.LiveFacts{Principal: "alice"})
	defer live.End()
	repo := &identityRepository{}
	host := &Host{process: &ProcessServices{IdentityBlocks: set, ALegLifecycle: coord, AdminBlocks: &adminBlockMutations{repository: repo, scope: "fleet-a", identity: set}}}
	const bearer = "management-secret-abc123"
	handler, err := management.NewHandler(management.Options{Address: "127.0.0.1:0", AuthMode: management.AuthModeBearer, BearerToken: bearer}, host)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path, body, token, origin string
		storeErr                          error
		want                              int
		category                          string
		writes                            int
	}{
		{http.MethodPut, "/blocks/principals/alice", `{"kind":"principal"}`, "", "", nil, 401, "", 0},
		{http.MethodPut, "/blocks/principals/alice", `{"kind":"principal"}`, bearer, "https://untrusted.example", nil, 403, "", 0},
		{http.MethodPut, "/blocks/principals/alice", `{"kind":"principal","ttl":"0s"}`, bearer, "", nil, 400, "invalid-block-ttl", 0},
		{http.MethodPut, "/blocks/principals/alice", `{"kind":"principal","reason":"bad\nreason"}`, bearer, "", nil, 400, "invalid-block", 0},
		{http.MethodPut, "/blocks/principals/alice", `{"kind":"principal","extra":true}`, bearer, "", nil, 400, "invalid-block-body", 0},
		{http.MethodDelete, "/blocks/principals/alice?kind=invalid", "", bearer, "", nil, 400, "invalid-block", 0},
		{http.MethodPut, "/blocks/principals/alice", `{"kind":"principal"}`, bearer, "", adminblocks.ErrCapacity, 409, "block-capacity", 1},
		{http.MethodPut, "/blocks/principals/alice", `{"kind":"principal","terminate_live":true}`, bearer, "", errors.New("private SQL connection detail"), 503, "admin-state-unavailable", 1},
		{http.MethodDelete, "/blocks/principals/alice?kind=principal", "", bearer, "", context.DeadlineExceeded, 503, "admin-state-unavailable", 1},
	} {
		repo.put = func(context.Context, string, adminblocks.Rule, time.Time) (adminblocks.Snapshot, error) {
			return adminblocks.Snapshot{Kind: adminblocks.Identity, Revision: 99}, tc.storeErr
		}
		repo.del = func(context.Context, string, adminblocks.Kind, string, scope.Qualifier, time.Time) (adminblocks.DeleteResult, error) {
			return adminblocks.DeleteResult{Snapshot: adminblocks.Snapshot{Kind: adminblocks.Identity, Revision: 99}, Found: true}, tc.storeErr
		}
		repo.writes = 0
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.token != "" {
			r.Header.Set("Authorization", "Bearer "+tc.token)
		}
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		w := httptest.NewRecorder()
		handler.Mux().ServeHTTP(w, r)
		if w.Code != tc.want || (tc.category != "" && strings.TrimSpace(w.Body.String()) != `{"category":"`+tc.category+`"}`) || repo.writes != tc.writes || !reflect.DeepEqual(before, set.List()) || live.Err() != nil {
			t.Fatalf("%s %s: %d %s writes=%d local=%v live=%v", tc.method, tc.body, w.Code, w.Body.String(), repo.writes, set.List(), live.Err())
		}
	}
}

func TestIdentityMutation_NilBindingRetainsLocalPath(t *testing.T) {
	t.Parallel()
	set := coreauth.NewBlockSet(nil, nil)
	host := &Host{process: &ProcessServices{IdentityBlocks: set}}
	key := coreauth.BlockKey{Kind: coreauth.PrincipalBlock, ID: "alice"}
	if _, err := host.PutIdentityBlock(t.Context(), key, "local", 0); err != nil || len(set.List()) != 1 {
		t.Fatalf("local put: %v %v", err, set.List())
	}
	if found, err := host.DeleteIdentityBlock(t.Context(), key); err != nil || !found || len(set.List()) != 0 {
		t.Fatalf("local delete: %v %v %v", found, err, set.List())
	}
	if found, err := host.DeleteIdentityBlock(t.Context(), key); err != nil || found {
		t.Fatalf("local absent delete: %v %v", found, err)
	}
}

func ipManagementCall(t *testing.T, host *Host) func(string, string, string) *httptest.ResponseRecorder {
	t.Helper()
	const bearer = "management-secret-abc123"
	handler, err := management.NewHandler(management.Options{Address: "127.0.0.1:0", AuthMode: management.AuthModeBearer, BearerToken: bearer}, host)
	if err != nil {
		t.Fatal(err)
	}
	return func(method, key, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/blocks/ips/"+url.PathEscape(key), strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		handler.Mux().ServeHTTP(w, r)
		return w
	}
}

func TestIPMutation_CommittedSnapshotNormalizationAndIngress(t *testing.T) {
	t.Parallel()
	set := coregeoip.NewIPBlocks(time.Now)
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	live := coord.StartObservedALeg("live", false, leglifecycle.LiveFacts{ClientIP: "::ffff:192.0.2.3"})
	other := coord.StartObservedALeg("other", false, leglifecycle.LiveFacts{ClientIP: "203.0.113.1"})
	defer live.End()
	defer other.End()
	repo := &identityRepository{}
	host := &Host{process: &ProcessServices{IPBlocks: set, ALegLifecycle: coord, AdminBlocks: &adminBlockMutations{repository: repo, scope: "fleet-a", address: set}}}
	call := ipManagementCall(t, host)
	var revision int64
	var committed adminblocks.Rule
	for _, tc := range []struct{ key, canonical string }{
		{"::ffff:192.0.2.12/120", "192.0.2.0/24"},
		{"192.0.2.42/24", "192.0.2.0/24"},
		{"2001:db8::1/64", "2001:db8::/64"},
	} {
		repo.put = func(ctx context.Context, sharing string, rule adminblocks.Rule, now time.Time) (adminblocks.Snapshot, error) {
			deadline, ok := ctx.Deadline()
			if !ok || deadline.After(time.Now().Add(2*time.Second)) || sharing != "fleet-a" || rule.Kind != adminblocks.Address || rule.Key != tc.canonical || rule.Reason != "provided" || !rule.ExpiresAt.Equal(now.Add(time.Minute)) {
				t.Fatalf("invalid durable input: scope=%s rule=%+v deadline=%v", sharing, rule, deadline)
			}
			if revision == 0 && (len(set.List()) != 0 || live.Err() != nil) {
				t.Fatal("local mutation/termination preceded commit")
			}
			committed = rule
			revision++
			return adminblocks.Snapshot{Kind: adminblocks.Address, Revision: revision, Rules: []adminblocks.Rule{rule, {Kind: adminblocks.Address, Key: "198.51.100.0/24"}}}, nil
		}
		w := call(http.MethodPut, tc.key, `{"ttl":"1m","reason":"provided","terminate_live":true}`)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"prefix":"`+tc.canonical+`"`) || strings.Contains(w.Body.String(), "provided") || w.Header().Get("Cache-Control") != "no-store" || len(set.List()) != 2 || !errors.Is(live.Err(), leglifecycle.ErrOperatorTerminated) || other.Err() != nil {
			t.Fatalf("put: %d %s writes=%d local=%v live=%v other=%v", w.Code, w.Body.String(), repo.writes, set.List(), live.Err(), other.Err())
		}
		found := false
		for _, row := range set.List() {
			if row.Prefix.String() == tc.canonical {
				found = row.ExpiresAt != nil && row.ExpiresAt.Equal(committed.ExpiresAt)
			}
		}
		if repo.writes != int(revision) || !found {
			t.Fatalf("mutation bypassed durable store or renewed expiry: writes=%d revision=%d rules=%v", repo.writes, revision, set.List())
		}
	}
	before := repo.writes
	ingress := selfdefense.Middleware(selfdefense.Input{IPBlocks: set, Resolver: geoipingress.ResolverConfig{Source: "x_forwarded_for", TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	for _, tc := range []struct {
		peer, forwarded string
		want            int
	}{
		{"10.0.0.1:443", "198.51.100.3", 403},
		{"10.0.0.1:443", "::ffff:198.51.100.3", 403},
		{"10.0.0.1:443", "invalid", 403},
		{"203.0.113.1:443", "198.51.100.3", 204},
		{"10.0.0.1:443", "192.0.2.3", 204},
	} {
		r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		r.RemoteAddr = tc.peer
		r.Header.Set("X-Forwarded-For", tc.forwarded)
		w := httptest.NewRecorder()
		ingress.ServeHTTP(w, r)
		if w.Code != tc.want || (tc.want == 403 && w.Body.String() != "Forbidden\n") {
			t.Fatalf("ingress %s/%s: %d %s", tc.peer, tc.forwarded, w.Code, w.Body.String())
		}
	}
	if repo.reads != 0 || repo.writes != before {
		t.Fatalf("admission store calls: reads=%d writes=%d", repo.reads, repo.writes)
	}
	repo.del = func(_ context.Context, sharing string, kind adminblocks.Kind, key string, _ scope.Qualifier, _ time.Time) (adminblocks.DeleteResult, error) {
		if sharing != "fleet-a" || kind != adminblocks.Address || key != "2001:db8::/64" {
			t.Fatalf("delete target: %s %s %s", sharing, kind, key)
		}
		return adminblocks.DeleteResult{Snapshot: adminblocks.Snapshot{Kind: adminblocks.Address, Revision: 4}}, nil
	}
	w := call(http.MethodDelete, "2001:db8::1/64", "")
	if w.Code != 404 || strings.TrimSpace(w.Body.String()) != `{"category":"not-found"}` || len(set.List()) != 0 {
		t.Fatalf("absent delete failed reconciliation: %d %s %v", w.Code, w.Body.String(), set.List())
	}
}

func TestIPMutation_UnavailableAndGuardsPreserveStateAndLiveWork(t *testing.T) {
	t.Parallel()
	set := coregeoip.NewIPBlocks(time.Now)
	prefix := netip.MustParsePrefix("192.0.2.0/24")
	if _, err := set.Put(prefix, 0, "last-known"); err != nil {
		t.Fatal(err)
	}
	before := set.List()
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	live := coord.StartObservedALeg("live", false, leglifecycle.LiveFacts{ClientIP: "192.0.2.3"})
	defer live.End()
	repo := &identityRepository{}
	host := &Host{process: &ProcessServices{IPBlocks: set, ALegLifecycle: coord, AdminBlocks: &adminBlockMutations{repository: repo, scope: "fleet-a", address: set}}}
	call := ipManagementCall(t, host)
	for _, tc := range []struct {
		method, key, body string
		storeErr          error
		want              int
		category          string
		writes            int
	}{
		{http.MethodPut, "invalid", "{}", nil, 400, "invalid-prefix", 0},
		{http.MethodPut, prefix.String(), `{"ttl":"0s"}`, nil, 400, "invalid-ttl", 0},
		{http.MethodPut, prefix.String(), `{"ttl":"721h"}`, nil, 400, "invalid-block", 0},
		{http.MethodPut, prefix.String(), `{"reason":"bad\nreason"}`, nil, 400, "invalid-block", 0},
		{http.MethodPut, prefix.String(), `{"extra":true}`, nil, 400, "invalid-body", 0},
		{http.MethodPut, prefix.String(), "{}", adminblocks.ErrCapacity, 409, "block-capacity", 1},
		{http.MethodPut, prefix.String(), `{"terminate_live":true}`, errors.New("private SQL connection detail"), 503, "admin-state-unavailable", 1},
		{http.MethodDelete, prefix.String(), "", context.DeadlineExceeded, 503, "admin-state-unavailable", 1},
	} {
		repo.put = func(context.Context, string, adminblocks.Rule, time.Time) (adminblocks.Snapshot, error) {
			return adminblocks.Snapshot{Kind: adminblocks.Address, Revision: 99}, tc.storeErr
		}
		repo.del = func(context.Context, string, adminblocks.Kind, string, scope.Qualifier, time.Time) (adminblocks.DeleteResult, error) {
			return adminblocks.DeleteResult{Snapshot: adminblocks.Snapshot{Kind: adminblocks.Address, Revision: 99}, Found: true}, tc.storeErr
		}
		repo.writes = 0
		w := call(tc.method, tc.key, tc.body)
		if w.Code != tc.want || strings.TrimSpace(w.Body.String()) != `{"category":"`+tc.category+`"}` || repo.writes != tc.writes || !reflect.DeepEqual(before, set.List()) || live.Err() != nil {
			t.Fatalf("%s %s: %d %s writes=%d local=%v live=%v", tc.method, tc.body, w.Code, w.Body.String(), repo.writes, set.List(), live.Err())
		}
	}
}

func TestIPMutation_DelayedDeleteAndStalePutCannotEraseNewerReblock(t *testing.T) {
	t.Parallel()
	set := coregeoip.NewIPBlocks(time.Now)
	repo := &identityRepository{}
	host := &Host{process: &ProcessServices{IPBlocks: set, AdminBlocks: &adminBlockMutations{repository: repo, scope: "fleet-a", address: set}}}
	prefix := netip.MustParsePrefix("192.0.2.0/24")
	repo.put = func(_ context.Context, _ string, rule adminblocks.Rule, _ time.Time) (adminblocks.Snapshot, error) {
		return adminblocks.Snapshot{Kind: adminblocks.Address, Revision: 4, Rules: []adminblocks.Rule{rule}}, nil
	}
	for _, found := range []bool{false, true} {
		repo.del = func(context.Context, string, adminblocks.Kind, string, scope.Qualifier, time.Time) (adminblocks.DeleteResult, error) {
			if _, err := host.PutIPBlock(t.Context(), prefix, 0, "newer"); err != nil {
				t.Fatal(err)
			}
			return adminblocks.DeleteResult{Snapshot: adminblocks.Snapshot{Kind: adminblocks.Address, Revision: 3}, Found: found, ReasonSupplied: found}, nil
		}
		got, reason, err := host.DeleteIPBlock(t.Context(), prefix)
		if err != nil || got != found || reason != found || !set.Denied(prefix.Addr()) {
			t.Fatalf("delayed delete: found=%v reason=%v err=%v rules=%v", got, reason, err, set.List())
		}
	}
	repo.put = func(context.Context, string, adminblocks.Rule, time.Time) (adminblocks.Snapshot, error) {
		return adminblocks.Snapshot{Kind: adminblocks.Address, Revision: 2}, nil
	}
	if _, err := host.PutIPBlock(t.Context(), prefix, 0, "older"); err != nil || !set.Denied(prefix.Addr()) {
		t.Fatalf("stale put changed snapshot: err=%v rules=%v", err, set.List())
	}
}

func TestIPSnapshot_ValidationBoundExpiryAndReasonPresence(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	set := coregeoip.NewIPBlocks(func() time.Time { return now })
	prefix := netip.MustParsePrefix("192.0.2.0/24")
	rule, err := coregeoip.NewIPBlockRule(prefix, time.Hour, "provided", now)
	if err != nil || !rule.ExpiresAt.Equal(now.Add(time.Hour)) || len(set.List()) != 0 {
		t.Fatalf("pure builder: %+v %v local=%v", rule, err, set.List())
	}
	for _, tc := range []struct {
		prefix netip.Prefix
		ttl    time.Duration
		reason string
	}{
		{netip.Prefix{}, 0, ""},
		{netip.MustParsePrefix("192.0.2.1/24"), 0, ""},
		{netip.MustParsePrefix("::ffff:192.0.2.1/128"), 0, ""},
		{prefix, -time.Second, ""},
		{prefix, coregeoip.MaxBlockTTL + time.Second, ""},
		{prefix, 0, "bad\nreason"},
		{prefix, 0, strings.Repeat("x", 257)},
	} {
		if _, err := coregeoip.NewIPBlockRule(tc.prefix, tc.ttl, tc.reason, now); !errors.Is(err, coregeoip.ErrInvalidIPBlock) {
			t.Fatalf("invalid rule accepted: %+v err=%v", tc, err)
		}
	}
	if err := set.ApplySnapshot(1, []coregeoip.IPBlockRule{rule}); err != nil {
		t.Fatal(err)
	}
	deadline := *rule.ExpiresAt
	*rule.ExpiresAt = now
	if !set.List()[0].ExpiresAt.Equal(deadline) {
		t.Fatal("snapshot retained caller expiry pointer")
	}
	rule.ExpiresAt = &deadline
	for _, revision := range []int64{0, 1} {
		if err := set.ApplySnapshot(revision, nil); err != nil || !set.Denied(prefix.Addr()) {
			t.Fatalf("stale/equal snapshot applied: revision=%d err=%v", revision, err)
		}
	}
	bad := rule
	bad.Reason = "bad\nreason"
	if err := set.ApplySnapshot(2, []coregeoip.IPBlockRule{{IPBlock: coregeoip.IPBlock{Prefix: netip.MustParsePrefix("203.0.113.0/24")}}, bad}); !errors.Is(err, coregeoip.ErrInvalidIPBlock) || len(set.List()) != 1 || !set.Denied(prefix.Addr()) {
		t.Fatalf("invalid snapshot changed state: %v %v", err, set.List())
	}
	bounded := make([]coregeoip.IPBlockRule, coregeoip.MaxIPBlocks+1)
	for i := range bounded {
		addr := netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)})
		bounded[i].Prefix = netip.PrefixFrom(addr, 32)
	}
	if err := set.ApplySnapshot(2, bounded); !errors.Is(err, coregeoip.ErrIPBlockCapacity) || !set.Denied(prefix.Addr()) || len(set.List()) != 1 {
		t.Fatalf("overbound snapshot changed state: %v count=%d", err, len(set.List()))
	}
	if err := set.ApplySnapshot(2, bounded[:coregeoip.MaxIPBlocks]); err != nil || len(set.List()) != 4096 {
		t.Fatalf("failed snapshot advanced high water or bound rejected: %v count=%d", err, len(set.List()))
	}
	expired := coregeoip.IPBlockRule{IPBlock: coregeoip.IPBlock{Prefix: netip.MustParsePrefix("203.0.113.0/24"), ExpiresAt: &now}}
	indefinite := coregeoip.IPBlockRule{IPBlock: coregeoip.IPBlock{Prefix: netip.MustParsePrefix("2001:db8::/64")}}
	if err := set.ApplySnapshot(3, []coregeoip.IPBlockRule{rule, expired, indefinite}); err != nil || len(set.List()) != 2 {
		t.Fatalf("replace/expiry: %v %v", err, set.List())
	}
	now = now.Add(time.Hour)
	if set.Denied(prefix.Addr()) || len(set.List()) != 1 || !set.Denied(indefinite.Prefix.Addr()) {
		t.Fatalf("propagation extended deadline: %v", set.List())
	}
	if removed, reason := set.Delete(prefix); removed || !reason {
		t.Fatalf("expired reason presence: removed=%v reason=%v", removed, reason)
	}
	if removed, reason := set.Delete(indefinite.Prefix); !removed || reason {
		t.Fatalf("empty reason presence: removed=%v reason=%v", removed, reason)
	}
}

func TestIPMutation_NilBindingRetainsLocalPath(t *testing.T) {
	t.Parallel()
	set := coregeoip.NewIPBlocks(time.Now)
	host := &Host{process: &ProcessServices{IPBlocks: set}}
	prefix := netip.MustParsePrefix("192.0.2.0/24")
	if _, err := host.PutIPBlock(t.Context(), prefix, 0, "local"); err != nil || !set.Denied(prefix.Addr()) {
		t.Fatalf("local put: %v %v", err, set.List())
	}
	for _, want := range []bool{true, false} {
		if found, reason, err := host.DeleteIPBlock(t.Context(), prefix); err != nil || found != want || reason != want || len(set.List()) != 0 {
			t.Fatalf("local delete: %v %v %v", found, reason, err)
		}
	}
}
