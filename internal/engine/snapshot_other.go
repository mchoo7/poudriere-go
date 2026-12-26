//go:build !freebsd

package engine

import (
	"fmt"
	"os"
	"strings"
	"time"
)

func buildClock() int64                { return time.Now().Unix() }
func systemStats(int) (string, string) { return "", "" }

func memoryBytes() int64 {
	data, _ := os.ReadFile("/proc/meminfo")
	var active int64
	for line := range strings.Lines(string(data)) {
		if _, err := fmt.Sscanf(line, "Active: %d kB", &active); err == nil {
			return active * 1024
		}
	}
	return 0
}
