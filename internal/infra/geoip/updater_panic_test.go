package geoip

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/stretchr/testify/require"
)

const geoIPPanicPayload = "private geoip update payload"

func TestManagedSchedulerSurvivesUpdatePanicsAndJoins(t *testing.T) {
	const child = "AIP_TEST_GEOIP_MANAGED_PANIC"
	if os.Getenv(child) != "1" {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), child+"=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}

	dir := t.TempDir()
	db, err := os.ReadFile(filepath.Join("testdata", "country.mmdb"))
	require.NoError(t, err)
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, err = writer.Write(db)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	var ticks int
	synctest.Test(t, func(t *testing.T) {
		active := &fakeReader{}
		svc := New(nil)
		require.NoError(t, svc.PublishVersion(t.Context(), active, "last-good"))
		outcomes := make(chan string, 1)
		entered := make(chan struct{})
		canceled := make(chan struct{})
		release := make(chan struct{})
		var log bytes.Buffer
		var requests int
		var closes atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			requests++
			switch requests {
			case 1:
				return &http.Response{StatusCode: http.StatusOK, Body: panickingDownload{Reader: bytes.NewReader(compressed.Bytes()), closes: &closes}}, nil
			case 2:
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(compressed.Bytes()))}, nil
			default:
				close(entered)
				<-req.Context().Done()
				close(canceled)
				<-release
				return nil, req.Context().Err()
			}
		})}
		updater, err := NewManagedUpdater(svc, ManagedConfig{
			Directory: dir, HTTPClient: client,
			Now: func() time.Time {
				ticks++
				if ticks == 1 {
					panic(geoIPPanicPayload)
				}
				return time.Now()
			},
			Observe: func(result string) {
				outcomes <- result
				if result == "updated" {
					panic(geoIPPanicPayload)
				}
			},
			Logger: slog.New(slog.NewTextHandler(&log, nil)),
		})
		require.NoError(t, err)
		require.NoError(t, svc.StartManagedUpdater(updater, coregeoip.MinUpdateInterval))
		for _, step := range []struct {
			outcome, country string
		}{
			{"failed", "US"},
			{"failed", "US"},
			{"updated", "CA"},
		} {
			require.Equal(t, step.outcome, <-outcomes)
			synctest.Wait()
			country, found, err := svc.LookupCountry(netip.MustParseAddr("192.0.2.1"))
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, step.country, country)
			if step.outcome == "failed" {
				require.Equal(t, "last-good", svc.Status().Version)
				require.False(t, active.isClosed())
			}
		}
		require.True(t, active.isClosed())
		manifest, err := readManifest(dir)
		require.NoError(t, err)
		require.Equal(t, manifest.Version, svc.Status().Version)
		require.Equal(t, int32(1), closes.Load())
		files, err := filepath.Glob(filepath.Join(dir, ".download-*"))
		require.NoError(t, err)
		require.Empty(t, files)
		require.Contains(t, log.String(), "result=failed panic_boundary=owned_worker operation=update_managed_geoip")
		require.Contains(t, log.String(), "operation=observe_geoip_update")
		require.NotContains(t, log.String(), geoIPPanicPayload)

		<-entered
		done := make(chan error, 1)
		go func() { done <- svc.Close() }()
		<-canceled
		synctest.Wait()
		select {
		case err := <-done:
			t.Errorf("Close returned before the scheduled update exited: %v", err)
		default:
		}
		close(release)
		if !t.Failed() {
			require.NoError(t, <-done)
		}
		require.False(t, svc.Ready())
		require.Equal(t, "failed", <-outcomes)
	})
	require.Equal(t, 4, ticks)
}

type panickingDownload struct {
	io.Reader
	closes *atomic.Int32
}

func (b panickingDownload) Close() error {
	b.closes.Add(1)
	panic(geoIPPanicPayload)
}

func TestGeoIPPublishCommitPanicReleasesCandidateAndFence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		active := &fakeReader{}
		svc := New(active)
		candidate := &fakeReader{}
		require.PanicsWithValue(t, geoIPPanicPayload, func() {
			_ = svc.PublishVersionWithCommit(t.Context(), candidate, "failed", func() error {
				panic(geoIPPanicPayload)
			})
		})
		require.True(t, candidate.isClosed())
		require.False(t, active.isClosed())
		require.Empty(t, svc.Status().Version)

		next := &fakeReader{}
		require.NoError(t, svc.PublishVersion(t.Context(), next, "next"))
		require.True(t, active.isClosed())
		require.Equal(t, "next", svc.Status().Version)
		require.NoError(t, svc.Close())
		require.True(t, next.isClosed())
	})
}
