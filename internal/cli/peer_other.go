//go:build !freebsd && !linux

package cli

import "syscall"

func peerID(fd uintptr) (uint32, []uint32, error) { return 0, nil, syscall.ENOTSUP }
