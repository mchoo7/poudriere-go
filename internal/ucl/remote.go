package ucl

/*
#include <stdlib.h>
*/
import "C"

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"time"
	"unicode/utf8"
)

// Only libucl's explicitly URL-enabled daemon configuration macro can
// reach this callback. Queue input and package manifests have no macros.
var includeClient = http.Client{
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || req.URL.User != nil ||
			via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
			return http.ErrUseLastResponse
		}
		return nil
	},
}

//export pdFetchInclude
func pdFetchInclude(name *C.char, length C.int, available C.size_t, size *C.size_t, budget *C.longlong) *C.char {
	// Bounds total network time with the parser lock held, including
	// optional includes, redirects and response bodies.
	if *budget <= 0 {
		return nil
	}
	start := time.Now()
	defer func() { *budget -= C.longlong(time.Since(start)) }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*budget))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, C.GoStringN(name, length), nil)
	if err != nil || req.URL.Hostname() == "" || req.URL.User != nil ||
		(req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return nil
	}
	resp, err := includeClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > int64(available) {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(available)+1))
	if err != nil || len(body) > int(available) || !utf8.Valid(body) || bytes.IndexByte(body, 0) >= 0 {
		return nil
	}
	*size = C.size_t(len(body))
	return C.CString(string(body))
}
