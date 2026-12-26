package config

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
)

// MasterMount uses the longest nested mount when deciding if the original
// master name fits. The digest is of the unmodified master name.
func (c Settings) MasterMount(master string) string {
	return c.masterMount(master, mountNameLimit)
}

func (c Settings) masterMount(master string, limit int) string {
	dir := filepath.Join(c.Data, ".m")
	path := filepath.Join(dir, strings.ReplaceAll(master, ":", "_"), "ref")
	suffix := "/var/db/ports"
	if c.Linux {
		suffix = "/compat/linux/proc"
	}
	if c.ForceMountHash || len(path)+len(suffix) >= limit-1 {
		digest := sha256.Sum256([]byte(master))
		return filepath.Join(dir, fmt.Sprintf("%x", digest[:3]), "ref")
	}
	return path
}
