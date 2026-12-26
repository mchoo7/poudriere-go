// Package ucl uses the vendored libucl for daemon policy, queue messages
// and legacy package manifests. The C sources are linked into the executable.
package ucl

/*
#cgo CFLAGS: -std=gnu11 -Wno-pointer-sign
#cgo CFLAGS: -I${SRCDIR}/../../external/libucl/include -I${SRCDIR}/../../external/libucl/src
#cgo CFLAGS: -I${SRCDIR}/../../external/libucl/klib -I${SRCDIR}/../../external/libucl/uthash
#cgo LDFLAGS: -lm
#include <stdlib.h>
#include "bridge.h"
*/
import "C"

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"unicode/utf8"
	"unsafe"
)

const documentLimit = C.PD_DOCUMENT_LIMIT

// DaemonConfig is the only entry point that enables includes.
func DaemonConfig(path string) ([]byte, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > documentLimit {
		return nil, fmt.Errorf("%s: invalid configuration file", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, info.Size()+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != info.Size() {
		return nil, fmt.Errorf("%s: configuration changed while reading", path)
	}
	out, err := convert(data, C.PD_CONFIG, path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return out, nil
}

func QueueData(data []byte) ([]byte, error) {
	return dataJSON(data, C.PD_QUEUE)
}

func PackageManifest(ctx context.Context, data []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := dataJSON(data, C.PD_MANIFEST)
	if err != nil {
		return nil, err
	}
	return out, ctx.Err()
}

func dataJSON(data []byte, mode C.enum_pd_mode) ([]byte, error) {
	if len(data) > documentLimit || !utf8.Valid(data) {
		return nil, errors.New("oversized or invalid input")
	}
	if json.Valid(data) {
		return data, nil
	}
	return convert(data, mode, "")
}

// This libucl revision lazily initializes a shared hash seed. Serialize
// native calls only. Ordinary JSON messages never acquire this lock.
var parserMu sync.Mutex

func convert(data []byte, mode C.enum_pd_mode, path string) ([]byte, error) {
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, errors.New("NUL in UCL document")
	}
	var filename, dir *C.char
	if mode == C.PD_CONFIG {
		filename, dir = C.CString(path), C.CString(filepath.Dir(path))
		defer C.free(unsafe.Pointer(filename))
		defer C.free(unsafe.Pointer(dir))
	}
	// The parser needs a writable, NUL-terminated buffer for its lifetime.
	input := C.CString(string(data))
	defer C.free(unsafe.Pointer(input))
	parserMu.Lock()
	result := C.pd_parse(input, C.size_t(len(data)), mode, filename, dir)
	parserMu.Unlock()
	defer C.free(unsafe.Pointer(result.json))
	if result.error[0] != 0 {
		return nil, errors.New(C.GoString(&result.error[0]))
	}
	out := C.GoBytes(unsafe.Pointer(result.json), C.int(result.len))
	if !utf8.Valid(out) || !json.Valid(out) {
		return nil, errors.New("invalid JSON from libucl")
	}
	return out, nil
}
