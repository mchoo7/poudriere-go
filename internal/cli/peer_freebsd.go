package cli

import (
	"syscall"
	"unsafe"
)

// LOCAL_PEERCRED returns struct xucred. Only read the stable prefix,
// leaving space for the credential's version-dependent tail.
func peerID(fd uintptr) (uint32, []uint32, error) {
	var cr struct {
		Version, UID uint32
		Count        int16
		Groups       [16]uint32
		Tail         [256]byte
	}
	size := uint32(unsafe.Sizeof(cr))
	_, _, errno := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, 0, 1, uintptr(unsafe.Pointer(&cr)), uintptr(unsafe.Pointer(&size)), 0)
	if errno != 0 {
		return 0, nil, errno
	}
	if cr.Version != 0 || cr.Count < 1 || cr.Count > 16 || size < 12+4*uint32(cr.Count) {
		return 0, nil, syscall.EINVAL
	}
	return cr.UID, cr.Groups[:cr.Count], nil
}
