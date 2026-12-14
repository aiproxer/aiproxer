//go:build productsmoke && linux

package productsmoke

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/testkit/capacity"
)

func capacityCPUSeconds(pid int) (float64, bool) {
	sample, ok := sampleCapacityResources(pid)
	if !ok || sample.CPUSeconds <= 0 {
		return 0, false
	}
	return sample.CPUSeconds, true
}

func sampleCapacityResources(pid int) (capacity.CapacityResourceSample, bool) {
	sample := capacity.CapacityResourceSample{At: time.Now()}
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err == nil {
		for line := range strings.SplitSeq(string(status), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			switch fields[0] {
			case "VmRSS:":
				if len(fields) >= 2 {
					if kib, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
						sample.RSSBytes = kib << 10
					}
				}
			case "Threads:":
				if len(fields) >= 2 {
					if threads, err := strconv.Atoi(fields[1]); err == nil {
						sample.Threads = threads
					}
				}
			}
		}
	}
	if entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid)); err == nil {
		sample.FDs = len(entries)
	}
	if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		if close := strings.LastIndex(string(stat), ") "); close >= 0 {
			fields := strings.Fields(string(stat)[close+2:])
			if len(fields) > 12 {
				utime, utimeErr := strconv.ParseUint(fields[11], 10, 64)
				stime, stimeErr := strconv.ParseUint(fields[12], 10, 64)
				if utimeErr == nil && stimeErr == nil {
					// Linux USER_HZ is 100 on the supported development hosts.
					sample.CPUSeconds = float64(utime+stime) / 100
				}
			}
		}
	}
	return sample, sample.RSSBytes > 0 || sample.FDs > 0 || sample.CPUSeconds > 0
}
