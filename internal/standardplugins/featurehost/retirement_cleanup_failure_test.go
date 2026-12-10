package featurehost

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/proxymemory"
	"github.com/stretchr/testify/require"
)

type failingDeleteStore struct{ err error }

func (s failingDeleteStore) DeleteALeg(context.Context, string) error { return s.err }

func TestRetirementCleanupFailureIsReportedAndReplayCacheStillEvicts(t *testing.T) {
	t.Parallel()

	const privateValue = "synthetic-private-value"
	deleter := failingDeleteStore{err: errors.New("delete refused: " + privateValue)}
	var log bytes.Buffer
	assertRetirementEvicts(t, deleter, slog.New(slog.NewJSONHandler(&log, nil)))

	logged := log.String()
	require.Contains(t, logged, "featurehost: A-leg retirement cleanup failed")
	require.Contains(t, logged, `"cleanup":"conversation_view_delete"`)
	require.NotContains(t, logged, privateValue)
	require.Contains(t, logged, `"reason":"delete_failed"`)
}

func TestRetirementCleanupPanicIsContainedAndReported(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer
	assertRetirementEvicts(t, panickingDeleteStore{}, slog.New(slog.NewJSONHandler(&log, nil)))

	logged := log.String()
	require.Contains(t, logged, "featurehost: A-leg retirement cleanup failed")
	require.Contains(t, logged, `"reason":"delete_panicked"`)
	require.NotContains(t, logged, "store exploded")
}

type panickingDeleteStore struct{}

func (panickingDeleteStore) DeleteALeg(context.Context, string) error {
	panic("store exploded")
}

func TestRetirementCleanupWarningPanicStillEvicts(t *testing.T) {
	t.Parallel()

	sink := &panickingRetirementSink{}
	logger := slog.New(slog.NewJSONHandler(sink, nil))
	assertRetirementEvicts(t, failingDeleteStore{err: errors.New("delete refused")}, logger)
	require.Equal(t, 1, sink.writes, "retirement must attempt the warning once")
}

type panickingRetirementSink struct{ writes int }

func (s *panickingRetirementSink) Write([]byte) (int, error) {
	s.writes++
	panic("retirement warning write failed")
}

func assertRetirementEvicts(t *testing.T, deleter conversationViewDeleter, logger *slog.Logger) {
	t.Helper()
	cache := proxymemory.NewDecisionCache(0)
	rt := &Runtime{logger: logger, proxyMemoryDecisions: cache}

	const aLegID = "aLeg-retirement-failure"
	principal := proxymemory.Principal{TenantID: "tenant", PrincipalID: "alice"}
	cache.Put(proxymemory.FirstTurnJob{
		Principal: principal,
		ALegID:    aLegID,
		Project:   proxymemory.Project{Key: "project", Label: "/work"},
	})
	_, status := cache.GetStatus(principal, aLegID)
	require.Equal(t, proxymemory.DecisionPending, status)

	cleanup := rt.alegRetirementCleanup(deleter)
	require.NotPanics(t, func() { cleanup(aLegID) })

	_, status = cache.GetStatus(principal, aLegID)
	require.Equal(t, proxymemory.DecisionAbsent, status)
}
