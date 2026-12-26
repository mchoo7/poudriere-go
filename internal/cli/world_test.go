package cli

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"poudriere/internal/config"
)

func TestWorldConfigurationAndMetadata(t *testing.T) {
	reg, work, jail := t.TempDir(), t.TempDir(), t.TempDir()
	for _, key := range []string{"make.conf", "src.conf", "src-env.conf"} {
		for _, prefix := range []string{"", "set-", "jail-", "jail-set-"} {
			if err := os.WriteFile(filepath.Join(reg, prefix+key), []byte(prefix+key+"\n"), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	env, err := worldConfig(reg, work, "set", "jail")
	if err != nil || !slices.Contains(env, "SRC_ENV_CONF="+work+"/src-env.conf") {
		t.Fatal(env, err)
	}
	for _, key := range []string{"make.conf", "src.conf", "src-env.conf"} {
		data, err := os.ReadFile(filepath.Join(work, key))
		if err != nil || string(data) != key+"\nset-"+key+"\njail-"+key+"\n" {
			t.Fatal(key, string(data), err)
		}
	}
	for key, value := range map[string]string{
		"usr/src/sys/conf/newvers.sh": "REVISION=\"15.1\"\nBRANCH=\"STABLE\"\nexit 1\n",
		"usr/include/sys/param.h":     "#define __FreeBSD_version 1501003 /* stable */\n",
	} {
		name := filepath.Join(jail, key)
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	info, err := worldMetadata(t.Context(), config.Settings{}, jail, "src=/src")
	if err != nil || info["version"] != "15.1-STABLE 1501003" {
		t.Fatal(info, err)
	}
	if !validKernel("GENERIC MINIMAL") || validKernel("GENERIC ../bad") {
		t.Fatal("kernel names")
	}
}

func TestUpdateStages(t *testing.T) {
	for _, tc := range []struct {
		name, target string
		stages       int
		want         string
	}{
		{"current", "", 0, "fetch"},
		{"patch", "", 1, "fetch,install"},
		{"world", "15.1-RELEASE", 1, "-r 15.1-RELEASE upgrade install,install"},
		{"old-libraries", "15.1-RELEASE", 2, "-r 15.1-RELEASE upgrade install,install,install"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			pending := filepath.Join(dir, "pending")
			var calls []string
			err := applyUpdate(tc.target, pending, func(args ...string) error {
				calls = append(calls, strings.Join(args, " "))
				if len(calls) == 1 && tc.stages > 0 {
					return os.Symlink("transaction", pending)
				}
				if len(calls) == tc.stages+1 && tc.stages > 0 {
					return os.Remove(pending)
				}
				return nil
			})
			if err != nil || strings.Join(calls, ",") != tc.want {
				t.Fatal(calls, err)
			}
		})
	}
	errFail := errors.New("world failed")
	if err := applyUpdate("15.1-RELEASE", filepath.Join(t.TempDir(), "pending"), func(...string) error { return errFail }); !errors.Is(err, errFail) {
		t.Fatal(err)
	}
}

func TestReleaseSources(t *testing.T) {
	if !slices.Contains(releaseSets(config.Settings{}, nil), "src.txz") {
		t.Fatal("missing default src")
	}
	if slices.Contains(releaseSets(config.Settings{}, flags{'S': {"/src"}}), "src.txz") {
		t.Fatal("external source ignored")
	}
	root := t.TempDir()
	fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root+"\nNO_SRC=yes")
	c, err := (config.Options{Etc: root}).Load()
	if err != nil || slices.Contains(releaseSets(c, nil), "src.txz") {
		t.Fatal(err)
	}
}

func TestExtraDists(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root+"\nEXTRA_DISTS=\"tests base-dbg\"\nNO_LIB32=yes")
	c, err := (config.Options{Etc: root}).Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := releaseSets(c, nil); !slices.Equal(got, []string{"base.txz", "games.txz", "src.txz", "tests.txz", "base-dbg.txz"}) {
		t.Fatal(got)
	}
}

func TestReleaseUpdateMethods(t *testing.T) {
	for _, m := range []string{"http", "ftp", "ftp-archive", "url=file:///tmp", "tar=base", "freebsdci"} {
		want := !strings.Contains(m, "=") && m != "freebsdci"
		if autoUpdateRelease(m, "14.5-RELEASE") != want || autoUpdateRelease(m, "16.0-CURRENT") {
			t.Fatal(m)
		}
	}
}
