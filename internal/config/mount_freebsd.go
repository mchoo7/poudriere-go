package config

import "syscall"

const mountNameLimit = len(syscall.Statfs_t{}.Mntonname)
