package build

import (
	"strconv"
	"syscall"
)

// The status and jail commands measure from the first status transition
// to the last. The public started/ended fields include other startup work,
// so leave the underlying summary intact for report and API consumers.
func (s *Store) StatusTimes(b Summary) Summary {
	r, _, err := s.openBuild(b.Master, b.Name)
	if err != nil {
		return b
	}
	defer r.Close()
	for _, name := range []string{".poudriere.status.journal%", ".poudriere.status"} {
		st, err := r.Lstat(name)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		stat, ok := st.Sys().(*syscall.Stat_t)
		if !ok || stat.Birthtimespec.Sec <= 0 {
			return b
		}
		b.Started = strconv.FormatInt(int64(stat.Birthtimespec.Sec), 10)
		b.Ended = strconv.FormatInt(st.ModTime().Unix(), 10)
		break
	}
	return b
}
