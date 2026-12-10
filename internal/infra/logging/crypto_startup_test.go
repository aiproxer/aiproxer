package logging

import (
	"bytes"
	"crypto/fips140"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestLogCryptoStartup_ReportsFIPSAndSHAVisibility(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, goos, goarch string
		cpuinfo            string
		readErr            error
		arm64SHA2          bool
		want               string
	}{
		{name: "linux SHA-NI", goos: "linux", goarch: "amd64", cpuinfo: "processor : 0\nflags\t: sse sha_ni avx2\nprocessor : 1\nflags : sha_ni avx2\n", want: "visible"},
		{name: "linux no SHA-NI", goos: "linux", goarch: "amd64", cpuinfo: "model name: sha_ni\nflags : sse sha_ni_extra\n", want: "not_visible"},
		{name: "mixed CPU flags", goos: "linux", goarch: "amd64", cpuinfo: "flags : sha_ni\nflags : sse\n", want: "not_visible"},
		{name: "unreadable cpuinfo", goos: "linux", goarch: "amd64", readErr: errors.New("unavailable"), want: "unknown"},
		{name: "missing flags", goos: "linux", goarch: "amd64", cpuinfo: "model name: sha_ni\n", want: "unknown"},
		{name: "arm64 SHA2", goos: "linux", goarch: "arm64", arm64SHA2: true, want: "visible"},
		{name: "arm64 no SHA2", goos: "linux", goarch: "arm64", want: "not_visible"},
		{name: "other OS", goos: "windows", goarch: "amd64", want: "unknown"},
		{name: "other architecture", goos: "linux", goarch: "riscv64", want: "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&out, nil))
			readFile := func(path string) ([]byte, error) {
				if path != "/proc/cpuinfo" || tt.goos != "linux" || tt.goarch != "amd64" {
					t.Fatalf("unexpected CPU-info read: %s", path)
				}
				return []byte(tt.cpuinfo), tt.readErr
			}
			logCryptoStartup(t.Context(), log, tt.goos, tt.goarch, readFile, tt.arm64SHA2)
			var record map[string]any
			if err := json.Unmarshal(out.Bytes(), &record); err != nil {
				t.Fatalf("expected one structured record, got %q: %v", out.String(), err)
			}
			if record["fips_enabled"] != fips140.Enabled() || record["fips_enforced"] != fips140.Enforced() || record["sha_acceleration"] != tt.want {
				t.Fatalf("want current FIPS state and SHA visibility %q, got %v", tt.want, record)
			}
			if tt.want != "visible" {
				if record["operator_note"] != "docs/crypto-acceleration.md" || !strings.Contains(out.String(), "hashing cost") {
					t.Fatalf("missing operator guidance: %v", record)
				}
			}
		})
	}
}
