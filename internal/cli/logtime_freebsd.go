package cli

import (
	"os"
	"syscall"
	"time"
)

func logBirth(st os.FileInfo) time.Time {
	ts := st.Sys().(*syscall.Stat_t).Birthtimespec
	if ts.Sec <= 0 {
		return st.ModTime()
	}
	return time.Unix(int64(ts.Sec), int64(ts.Nsec))
}
