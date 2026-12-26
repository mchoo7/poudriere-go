package cli

import (
	"bufio"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"poudriere/internal/build"
)

func register(base, name string, meta map[string]string) (int, error) {
	var err error
	if err = os.MkdirAll(base, 0755); err != nil {
		return 1, err
	}
	dest := filepath.Join(base, name)
	if _, e := os.Lstat(dest); !os.IsNotExist(e) {
		return 2, fmt.Errorf("%s already registered", name)
	}
	tmp, err := os.MkdirTemp(base, ".register-")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(tmp)
	for key, value := range meta {
		if err = os.WriteFile(filepath.Join(tmp, key), []byte(value+"\n"), 0644); err != nil {
			return 1, err
		}
	}
	if err = os.Chmod(tmp, 0755); err != nil {
		return 1, err
	}
	if err = os.Rename(tmp, dest); err != nil {
		return 1, err
	}

	return 0, nil
}

func listCatalog(base string, jail, namesOnly, quiet bool) error {
	entries, err := os.ReadDir(base)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var lines []string
	header := "PORTSTREE\tMETHOD\tTIMESTAMP\tPATH"
	if jail {
		header = "JAILNAME\tVERSION\tOSVERSION\tARCH\tMETHOD\tTIMESTAMP\tPATH"
	}
	if namesOnly {
		header, _, _ = strings.Cut(header, "\t")
	}

	for _, entry := range entries {
		if !entry.IsDir() || !build.Valid(entry.Name()) {
			continue
		}
		if namesOnly {
			lines = append(lines, entry.Name())
			continue
		}
		get := func(field string) string {
			b, _ := os.ReadFile(filepath.Join(base, entry.Name(), field))
			return strings.TrimSpace(string(b))
		}
		fields := []string{entry.Name()}
		mnt := get("mnt")
		if jail {
			var osversion string
			if f, err := os.Open(filepath.Join(mnt, "usr/include/sys/param.h")); err == nil {
				scan := bufio.NewScanner(f)
				for scan.Scan() {
					parts := strings.Fields(scan.Text())
					if len(parts) >= 3 && parts[0] == "#define" && parts[1] == "__FreeBSD_version" {
						osversion = parts[2]
						break
					}
				}
				f.Close()
			}
			fields = append(fields, strings.TrimSpace(get("version")+" "+get("version_vcs")), osversion, get("arch"))
		}
		var stamp string
		if t, err := strconv.ParseInt(get("timestamp"), 10, 64); err == nil {
			stamp = time.Unix(t, 0).Format("2006-01-02 15:04:05")
		}
		fields = append(fields, get("method"), stamp, mnt)
		lines = append(lines, strings.Join(fields, "\t"))
	}
	if jail && !namesOnly {
		slices.SortFunc(lines, func(left, right string) int {
			a, b := strings.Split(left, "\t"), strings.Split(right, "\t")
			if n := versionOrder(a[1], b[1]); n != 0 {
				return n
			}
			return cmp.Or(strings.Compare(a[3], b[3]), strings.Compare(a[0], b[0]))
		})
	}
	return display(header, lines, quiet)
}

// Compare successive digit groups numerically, as sort -V does for releases.
func versionOrder(a, b string) int {
	digits := func(s string) int {
		i := 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		return i
	}
	for len(a) > 0 && len(b) > 0 {
		i, j := digits(a), digits(b)
		if i > 0 && j > 0 {
			x, y := strings.TrimLeft(a[:i], "0"), strings.TrimLeft(b[:j], "0")
			if n := cmp.Or(cmp.Compare(len(x), len(y)), strings.Compare(x, y)); n != 0 {
				return n
			}
			a, b = a[i:], b[j:]
		} else {
			if a[0] != b[0] {
				return cmp.Compare(a[0], b[0])
			}
			a, b = a[1:], b[1:]
		}
	}
	return cmp.Compare(len(a), len(b))
}
