package cli

import (
	"strings"
	"testing"

	"poudriere/internal/build"
)

func TestLiveJobs(t *testing.T) {
	var out strings.Builder
	showJobs(&out, []build.Job{
		{ID: "01", Status: "idle:"},
		{ID: "02", Status: "package", Origin: "misc/foo", Flavor: "small", Package: "foo-1", Started: "35", Elapsed: "99"},
	}, map[string]resourceUse{"02": {cpu: 98.5, memory: 2, tmpfs: 1048576}}, 100)
	got := strings.Join(strings.Fields(out.String()), " ")
	if strings.Contains(got, "[01]") || !strings.Contains(got, "[02] 00:01:05 misc/foo@small | foo-1 package 00:00:01 1.00 MiB 98.5% 2.0%") {
		t.Fatal(got)
	}
}
