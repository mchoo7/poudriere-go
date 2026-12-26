package cli

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

func mountString(b []int8) string {
	var s strings.Builder
	for _, c := range b {
		if c == 0 {
			break
		}
		s.WriteByte(byte(c))
	}
	return s.String()
}

// Use kernel paths directly. Splitting mount -p on whitespace can miss
// a mount under a jail with a space in its path.
func (t managedTree) checkMounts() error {
	const mntNowait = 2
	mounts := make([]syscall.Statfs_t, 64)
	for {
		n, err := syscall.Getfsstat(mounts, mntNowait)
		if err != nil {
			return err
		}
		if n < len(mounts) {
			mounts = mounts[:n]
			break
		}
		mounts = make([]syscall.Statfs_t, n*2)
	}
	var children []string
	for i := range mounts {
		m := &mounts[i]
		path := mountString(m.Mntonname[:])
		if path != t.path && !strings.HasPrefix(path, t.path+"/") {
			continue
		}
		kind := mountString(m.Fstypename[:])
		if path == t.path && t.dataset != "" && kind == "zfs" && mountString(m.Mntfromname[:]) == t.dataset {
			continue
		}
		// Only a failed installation into a newly created tree can leave
		// temporary jail mounts that we own. Never detach a host filesystem.
		if t.jail && t.root != nil {
			switch {
			case path == t.path+"/dev" && kind == "devfs",
				path == t.path+"/dev/fd" && kind == "fdescfs",
				path == t.path+"/proc" && kind == "procfs",
				path == t.path+"/compat/linux/proc" && kind == "linprocfs":
				children = append(children, path)
				continue
			}
		}
		return fmt.Errorf("unexpected %s mount at %s", kind, path)
	}
	slices.Sort(children)
	for _, path := range slices.Backward(children) {
		if real, err := filepath.EvalSymlinks(path); err != nil || real != path {
			return fmt.Errorf("mount path changed at %s", path)
		}
		if err := syscall.Unmount(path, 0); err != nil {
			return fmt.Errorf("unmount %s: %w", path, err)
		}
	}
	return nil
}
