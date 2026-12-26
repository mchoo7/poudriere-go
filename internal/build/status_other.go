//go:build !freebsd

package build

// Use the recorded timestamps where FreeBSD file birth times are unavailable.
func (s *Store) StatusTimes(b Summary) Summary { return b }
