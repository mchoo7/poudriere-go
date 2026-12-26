package freebsd

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"poudriere/internal/config"
	"poudriere/internal/engine"
)

func TestListedPortAlsoRequiredAsSubpackage(t *testing.T) {
	tasks := []engine.Task{{
		Origin: "misc/plain", Package: "plain-1", Subpackage: "extra",
		Subpackages: map[string]string{"extra": "plain-extra-1"}, Test: true,
	}}
	requested := map[string]map[string]string{
		"misc/plain": {"": "listed", "extra": "misc/dep"},
	}
	outputs, err := splitOutputs(&tasks, map[string]string{"misc/plain": "plain-1"}, map[string]int{"plain-1": 0}, requested, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 2 || !tasks[0].Test || tasks[1].Test || tasks[0].RequiredBy != "listed" || tasks[1].RequiredBy != "misc/dep" {
		t.Fatalf("jobs: %+v", tasks)
	}
	if outputs["plain-1"]["extra"] != (output{"plain-extra-1", "plain-extra-1"}) {
		t.Fatal(outputs)
	}
	for i, want := range []string{"misc/plain", "misc/plain~extra"} {
		origin, pkg := tasks[i].Display()
		if origin != want || !slices.Equal(tasks[i].Archives(), []string{pkg}) {
			t.Fatal(origin, pkg, tasks[i].Archives())
		}
	}
	if _, err := engine.Plan(tasks); err != nil {
		t.Fatal(err)
	}
}

func TestSubpackageGroup(t *testing.T) {
	task := engine.Task{Origin: "misc/plain", Package: "plain-1", Subpackages: map[string]string{"extra": "plain-extra-1"}, Restricted: true}
	if _, err := engine.Plan([]engine.Task{task, {Origin: "misc/duplicate", Package: "plain-extra-1"}}); err == nil {
		t.Fatal("allowed two producers of one archive")
	}
	g, err := engine.Plan([]engine.Task{task, {Origin: "misc/dep", Package: "dep-1", Deps: []string{"plain-1"}}})
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	repo, err := openRepository(root, "first", false)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	if _, err = repo.Prepare(g, nil, false, false); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(repo.dir+"/All", 0755); err != nil {
		t.Fatal(err)
	}
	for _, pkg := range append(task.Archives(), "dep-1") {
		if err = os.WriteFile(repo.dir+"/All/"+pkg+".pkg", []byte(pkg), 0644); err != nil {
			t.Fatal(err)
		}
	}
	built := map[string]bool{"plain-1": true, "dep-1": true}
	if err = repo.Publish(t.Context(), g, built); err != nil {
		t.Fatal(err)
	}
	if !cachedGroup(repo.dir, task, repo.current) {
		t.Fatal("archive group missing")
	}
	if err = os.WriteFile(repo.dir+"/All/plain-extra-1.pkg", []byte("corrupt"), 0644); err != nil {
		t.Fatal(err)
	}
	if cachedGroup(repo.dir, task, repo.current) {
		t.Fatal("reused corrupt subpackage")
	}
	repo.Close()
	next, err := openRepository(root, "second", false)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	rebuild, err := next.Prepare(g, nil, false, false)
	if err != nil || !slices.Equal(rebuild.Packages(), []string{"plain-1", "dep-1"}) {
		t.Fatalf("wrong repair plan %v %v", rebuild, err)
	}
	for _, pkg := range task.Archives() {
		if err = os.WriteFile(next.dir+"/All/"+pkg+".pkg", []byte(pkg), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err = next.CleanRestricted(g, built); err != nil {
		t.Fatal(err)
	}
	for _, pkg := range task.Archives() {
		if _, err = os.Stat(next.dir + "/All/" + pkg + ".pkg"); !os.IsNotExist(err) {
			t.Fatal("restricted package retained", pkg)
		}
	}
}

func TestHashAliasConfined(t *testing.T) {
	root := t.TempDir()
	dir := root + "/All"
	if err := os.MkdirAll(dir+"/Hashed", 0755); err != nil {
		t.Fatal(err)
	}
	target := "Hashed/name-1~abc.pkg"
	if err := os.WriteFile(dir+"/"+target, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{target, "../name-1.pkg", "Hashed/name-1~bad.pkg", "Hashed/other-1~abc.pkg", "Hashed/../Hashed/name-1~abc.pkg"} {
		if err := os.Symlink(link, dir+"/name-1.pkg"); err != nil {
			t.Fatal(err)
		}
		_, err := digest(root, "name-1", io.Discard)
		if (err == nil) != (link == target) {
			t.Errorf("alias %s: %v", link, err)
		}
		if err = os.Remove(dir + "/name-1.pkg"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPinRegistration(t *testing.T) {
	path := t.TempDir()
	pin, err := PinRegistration(path)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	other, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err = syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		t.Fatal("allowed concurrent modification")
	}
	pin.Close()
	if err = syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err = PinRegistration(path); err == nil {
		t.Fatal("used a mutating registry entry")
	}
}

func TestImageSizes(t *testing.T) {
	for s, expected := range map[string]int64{"32m": 32 << 20, "1GB": 1 << 30, "": 0, "1024": 1024} {
		if n, e := imageSize(s); e != nil || n != expected {
			t.Error(s, n, e)
		}
	}
	for _, s := range []string{"-12", "1024y", "9223372036854775807G", "/dev/md0"} {
		if _, e := imageSize(s); e == nil {
			t.Error(s)
		}
	}
}
func TestBinarySelection(t *testing.T) {
	c := config.Settings{FetchBranch: "quarterly", Whitelist: []string{"lib*"}, FetchBlacklist: []string{"libbad"}}
	p := Pool{layout: &Layout{Settings: c}}
	for name, want := range map[string]bool{"pkg-2": false, "other-1": false, "libbad-1": false, "libok-1": true} {
		if p.canFetch(engine.Task{Package: name}) != want {
			t.Error(name)
		}
	}
	if p.canFetch(engine.Task{Package: "libok-1", Test: true}) || p.canFetch(engine.Task{Package: "libok-1", Restricted: true}) {
		t.Fatal("unsafe fetch")
	}
	data, err := fetchConfig(c)
	if err != nil || !strings.Contains(string(data), "fingerprints") {
		t.Fatal(string(data), err)
	}
	c.FetchBranch = "file://" + filepath.Join(t.TempDir(), "repo")
	if _, err = fetchConfig(c); err == nil {
		t.Fatal("accepted local repository")
	}
}

func TestExpireOwnedOnly(t *testing.T) {
	root := t.TempDir()
	for _, s := range []string{"legacy", "current", "old", "interrupted"} {
		if err := os.Mkdir(root+"/.real_"+s, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []string{"current", "old"} {
		if err := os.WriteFile(root+"/.records_"+s, []byte("{}"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	r := Repository{root: root, generation: ".real_current", keepGenerations: 1}
	if err := r.expire(); err != nil {
		t.Fatal(err)
	}
	if _, e := os.Stat(root + "/.real_old"); !os.IsNotExist(e) {
		t.Fatal(e)
	}
	for _, s := range []string{"legacy", "current", "interrupted"} {
		if _, e := os.Stat(root + "/.real_" + s); e != nil {
			t.Fatal(e)
		}
	}
}

func TestFootprint(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"usr/local", "usr/ports", "var/db/pkg", "ignored"} {
		if err := os.MkdirAll(root+"/"+d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	l := Layout{workerRoot: root, Settings: config.Settings{Excludes: []string{"/ignored"}}}
	before, e := l.footprint(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	for _, d := range []string{"usr/local", "usr/ports", "var/db/pkg", "ignored"} {
		if err := os.WriteFile(root+"/"+d+"/test", nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	after, e := l.footprint(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	var out strings.Builder
	if before.compare(after, &out) == nil || !strings.Contains(out.String(), "+ /usr/local/test") || strings.Count(out.String(), "+ ") != 1 {
		t.Error(out.String())
	}
}

func TestFlatPublishAndReuse(t *testing.T) {
	root := t.TempDir()
	pool := Pool{layout: &Layout{Packages: root, Settings: config.Settings{FlatRepo: true}}}
	task := engine.Task{Origin: "devel/a", Package: "a-1"}
	g, e := engine.Plan([]engine.Task{task})
	if e != nil {
		t.Fatal(e)
	}
	for i, name := range []string{"first", "second"} {
		r, e := pool.Repository(t.Context(), name, false)
		if e != nil {
			t.Fatal(e)
		}
		pending, e := r.Prepare(g, nil, false, false)
		if e != nil || len(pending.Packages()) != 1-i {
			t.Fatalf("pending=%v err=%v", pending, e)
		}
		if i == 0 {
			if e = os.MkdirAll(r.dir+"/All/Hashed", 0755); e != nil {
				t.Fatal(e)
			}
			if e = os.WriteFile(r.dir+"/All/Hashed/a-1~abc.pkg", []byte("archive"), 0644); e != nil {
				t.Fatal(e)
			}
			if e = os.Symlink("Hashed/a-1~abc.pkg", r.dir+"/All/a-1.pkg"); e != nil {
				t.Fatal(e)
			}
		}
		if e = r.Publish(t.Context(), g, map[string]bool{task.Package: true}); e != nil {
			t.Fatal(e)
		}
		if e = r.Close(); e != nil {
			t.Fatal(e)
		}
		if data, e := os.ReadFile(root + "/All/a-1.pkg"); e != nil || string(data) != "archive" {
			t.Fatal(string(data), e)
		}
		if _, e = os.Lstat(root + "/.latest"); !os.IsNotExist(e) {
			t.Fatal("unexpected atomic layout")
		}
		if _, e = os.Stat(r.dir); !os.IsNotExist(e) {
			t.Fatal("stale transaction")
		}
	}
	if _, e = os.Stat(root + "/All/Hashed/a-1~abc.pkg"); !os.IsNotExist(e) {
		t.Fatal("stale hashed archive")
	}
}
