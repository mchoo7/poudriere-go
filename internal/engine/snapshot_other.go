//go:build !freebsd

package engine

import "time"

func buildClock() int64                { return time.Now().Unix() }
func systemStats(int) (string, string) { return "", "" }
