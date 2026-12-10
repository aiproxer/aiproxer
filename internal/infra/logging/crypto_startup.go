package logging

import (
	"context"
	"crypto/fips140"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"strings"

	"golang.org/x/sys/cpu"
)

// LogCryptoStartup reports FIPS state and SHA acceleration visibility at host startup.
func LogCryptoStartup(ctx context.Context, log *slog.Logger) {
	logCryptoStartup(ctx, log, runtime.GOOS, runtime.GOARCH, os.ReadFile, cpu.ARM64.HasSHA2)
}

func logCryptoStartup(ctx context.Context, log *slog.Logger, goos, goarch string, readFile func(string) ([]byte, error), arm64SHA2 bool) {
	visibility := shaAccelerationVisibility(goos, goarch, readFile, arm64SHA2)
	level := slog.LevelInfo
	attrs := []slog.Attr{
		slog.Bool("fips_enabled", fips140.Enabled()),
		slog.Bool("fips_enforced", fips140.Enforced()),
		slog.String("sha_acceleration", visibility),
	}
	if visibility != "visible" {
		level = slog.LevelWarn
		attrs = append(attrs,
			slog.String("detail", "SHA acceleration is not confirmed; hashing cost may be higher"),
			slog.String("operator_note", "docs/crypto-acceleration.md"),
		)
	}
	log.LogAttrs(ctx, level, "crypto startup diagnostic", attrs...)
}

func shaAccelerationVisibility(goos, goarch string, readFile func(string) ([]byte, error), arm64SHA2 bool) string {
	switch {
	case goarch == "arm64":
		if arm64SHA2 {
			return "visible"
		}
		return "not_visible"
	case goos == "linux" && goarch == "amd64":
		info, err := readFile("/proc/cpuinfo")
		if err != nil {
			return "unknown"
		}
		visibility := "unknown"
		for line := range strings.SplitSeq(string(info), "\n") {
			key, value, ok := strings.Cut(line, ":")
			if !ok || strings.TrimSpace(key) != "flags" {
				continue
			}
			if !slices.Contains(strings.Fields(value), "sha_ni") {
				return "not_visible"
			}
			visibility = "visible"
		}
		return visibility
	default:
		return "unknown"
	}
}
