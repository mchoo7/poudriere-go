//go:build !freebsd

package cli

import (
	"os"
	"time"
)

func logBirth(st os.FileInfo) time.Time { return st.ModTime() }
