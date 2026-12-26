package engine

import (
	"context"
	"os/exec"
	"syscall"
	"time"
	"unsafe"
)

// Poudriere stores CLOCK_MONOTONIC seconds in snap_now and worker records.
// Journal prefixes and .started/.ended use the wall clock.
func buildClock() int64 {
	const clockMonotonic = 4
	var ts syscall.Timespec
	if _, _, err := syscall.Syscall(syscall.SYS_CLOCK_GETTIME, clockMonotonic, uintptr(unsafe.Pointer(&ts)), 0); err != 0 {
		return time.Now().Unix()
	}
	return int64(ts.Sec)
}

func systemStats(parallel int) (string, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	load, _ := exec.CommandContext(ctx, "/sbin/sysctl", "-n", "vm.loadavg").Output()
	swap, _ := exec.CommandContext(ctx, "/usr/sbin/swapinfo", "-k").Output()
	return formatLoad(string(load), parallel), formatSwap(string(swap))
}

func memoryBytes() int64 {
	pages, err := syscall.SysctlUint32("vm.stats.vm.v_active_count")
	if err != nil {
		return 0
	}
	return int64(pages) * int64(syscall.Getpagesize())
}
