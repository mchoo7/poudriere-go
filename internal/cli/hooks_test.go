package cli

import (
	"fmt"
	"os"
	"sync"
	"testing"

	"poudriere/internal/config"
)

func TestHookShellExports(t *testing.T) {
	d := t.TempDir()
	if err := os.MkdirAll(d+"/poudriere.d/hooks", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d+"/poudriere.conf", []byte(`
BASEFS=/data
NO_ZFS=yes
export HOOK_VALUE="one
two"
LOCAL_VALUE=private
`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d+"/poudriere.d/hooks/pkgbuild.sh", []byte(`printf '%s\n' "$HOOK_VALUE" "$FLAG" "${LOCAL_VALUE-unset}" "$MASTERNAME" "$MY_JOBID" "$@" >"$DEST"`), 0644); err != nil {
		t.Fatal(err)
	}
	b := buildOptions{Options: config.Options{Etc: d, Command: "bulk", Jail: "j", Tree: "t", Set: "s", Defaults: []string{"DEST=" + d + "/result", "FLAG=$(false) and spaces"}}, buildHook: true, name: "build"}
	c, err := b.Load()
	if err != nil {
		t.Fatal(err)
	}
	if err = b.hooks(t.Context(), c, "/packages").Call("pkgbuild", 3, "success", "misc/port", "port-1"); err != nil {
		t.Fatal(err)
	}
	if got, e := os.ReadFile(d + "/result"); e != nil || string(got) != "one\ntwo\n$(false) and spaces\nunset\nj-t-s\n03\nsuccess\nmisc/port\nport-1\n" {
		t.Fatal(string(got), e)
	}
}

func TestParallelBuilderHooks(t *testing.T) {
	d := t.TempDir()
	fixture(t, d, "hooks/builder.sh", `test "$2" = "$MY_JOBID" && test "$2" = "$MY_BUILDER_ID"`)
	b := buildOptions{Options: config.Options{Jail: "test", Tree: "default"}}
	h := b.hooks(t.Context(), config.Settings{Registry: d, Data: d}, "/packages")
	var group sync.WaitGroup
	for id := 1; id <= 16; id++ {
		group.Go(func() {
			if err := h("builder", id, "start", fmt.Sprintf("%02d", id)); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
}
