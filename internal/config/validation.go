package config

import (
	"fmt"
	"strconv"
)

func validateSettings(vals map[string]string) error {
	if vals["DATA"] == "" {
		return fmt.Errorf("missing data directory")
	}
	switch vals["WRKDIR_ARCHIVE_FORMAT"] {
	case "tar", "tgz", "tbz", "txz", "tzst":
	default:
		return InvalidWorkFormat(vals["WRKDIR_ARCHIVE_FORMAT"])
	}
	if raw := vals["TMPFS_LIMIT"]; raw != "" {
		if n, e := strconv.Atoi(raw); e != nil || n < 0 {
			return fmt.Errorf("invalid TMPFS_LIMIT: %s", raw)
		}
	}
	if vals["KEEP_OLD_PACKAGES"] == "yes" {
		keep, _ := strconv.Atoi(vals["KEEP_OLD_PACKAGES_COUNT"])
		if keep < 1 {
			return fmt.Errorf("invalid KEEP_OLD_PACKAGES_COUNT")
		}
	}
	return nil
}
