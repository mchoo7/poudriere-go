package storage

// SQLite's amalgamation uses __signbit on FreeBSD.

// #cgo LDFLAGS: -lm
import "C"
