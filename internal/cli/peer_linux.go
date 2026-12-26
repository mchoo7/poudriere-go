package cli

import "syscall"

func peerID(fd uintptr) (uint32, []uint32, error) {
	cr, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	if err != nil {
		return 0, nil, err
	}
	return cr.Uid, []uint32{cr.Gid}, nil
}
