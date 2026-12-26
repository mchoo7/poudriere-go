package build

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPublishIndexes(t *testing.T) {
	root := t.TempDir()
	jail := root + "/j-default"
	for _, name := range []string{"082d07dd3349", "20261107_aaaaaaaaaaaa", "ce97aa4dd1d9"} {
		put(t, jail+"/"+name, ".data.mini.json", `{"buildname":"`+name+`"}`)
	}
	put(t, jail+"/starting", ".data.mini.json", "")
	link(t, jail+"/latest-done", "ce97aa4dd1d9")
	for _, latest := range []string{"", "missing", "starting", "../escape", "082d07dd3349"} {
		if latest != "" {
			link(t, jail+"/latest", latest)
		}
		if err := Publish("jail", jail); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(jail + "/.data.json")
		if err != nil {
			t.Fatal(err)
		}
		var v struct{ Builds map[string]json.RawMessage }
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatal(err)
		}
		want := 3
		if latest == "082d07dd3349" {
			want++
			if string(v.Builds["latest"]) != `"082d07dd3349"` {
				t.Fatal(string(b))
			}
		}
		if len(v.Builds) != want || strings.Contains(string(b), "latest-done") || strings.Contains(string(b), "stats") {
			t.Fatal(string(b))
		}
	}
}

func TestPublishSnapshots(t *testing.T) {
	root := t.TempDir()
	master := root + "/j-default"
	dir := master + "/one"
	for k, v := range map[string]string{
		"mastername": "j-default", "buildname": "one", "status": "building:", "started": "100",
		"ports.ignored": "misc/foo@flavor foo-1 \"why\" \\ test\nhalf-written",
		"ports.skipped": "misc/bar bar-1 foo-1\n", "stats_queued": "2",
	} {
		put(t, dir, ".poudriere."+k, v)
	}
	put(t, dir, ".data.mini.json", `{"buildname":"one","ended":"120","stats":{"failed":"4"}}`)
	link(t, master+"/latest", "one")
	for _, item := range []struct{ kind, path string }{{"build", dir}, {"jail", master}, {"top", root}} {
		if err := Publish(item.kind, item.path); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(item.path + "/.data.json")
		if err != nil || !json.Valid(data) || strings.Contains(string(data), "ended\":\"120") {
			t.Fatal(string(data), err)
		}
	}
	var b Build
	data, _ := os.ReadFile(dir + "/.data.json")
	if err := json.Unmarshal(data, &b); err != nil {
		t.Fatal(err)
	}
	if len(b.Ports["ignored"]) != 1 || b.Ports["ignored"][0].Reason != `"why" \ test` || b.Skipped["foo-1"] != 1 || b.Count("failed") != 0 {
		t.Fatal(string(data))
	}
	stamp := time.Unix(500, 0)
	if err := os.Chtimes(dir+"/.data.json", stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if err := Publish("build", dir); err != nil {
		t.Fatal(err)
	}
	if fi, e := os.Stat(dir + "/.data.json"); e != nil || !fi.ModTime().Equal(stamp) {
		t.Fatal("replaced unchanged report")
	}
	data, _ = os.ReadFile(dir + "/.data.mini.json")
	if strings.Contains(string(data), "ports") || strings.Contains(string(data), "jobs") {
		t.Fatal(string(data))
	}
}

func TestCrashedReport(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, ".poudriere.buildname", "test")
	put(t, dir, ".poudriere.status.01", "idle:\n")
	put(t, dir, ".poudriere.ports.failed", "misc/foo@default foo-1 crashed crashed\n")
	if err := Publish("build", dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dir + "/.data.json")
	if err != nil || !strings.Contains(string(data), `"elapsed":""`) || !strings.Contains(string(data), `"status":"idle:"`) {
		t.Fatal(err, string(data))
	}
}
