package freebsd

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"poudriere/internal/config"
	"poudriere/internal/engine"
	"poudriere/internal/storage"
)

func TestMetadataCache(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires git")
	}
	l := &Layout{Ports: t.TempDir(), Base: t.TempDir(), Options: t.TempDir(), JailVersion: "15.1-RELEASE", Settings: config.Settings{Data: t.TempDir(), Registry: t.TempDir(), GitCommand: git}}
	p := Pool{layout: l, Selectors: config.Options{Jail: "j", Tree: "t"}}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command(git, append([]string{"-C", l.Ports, "-c", "user.name=Test", "-c", "user.email=test@example.org", "-c", "commit.gpgsign=false"}, args...)...)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, b)
		}
	}
	write := func(path, s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0644); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q")
	write(l.Ports+"/Makefile", "all:\n")
	run("add", "Makefile")
	run("commit", "-qm", "ports")
	if p.metadataKey(t.Context()) != "" {
		t.Fatal("cache enabled by default")
	}
	l.Settings.MetadataCache = true
	cache := p.metadataCache(t.Context())
	if cache == nil {
		t.Fatal("clean Git checkout was not cacheable")
	}
	task := engine.Task{Origin: "devel/a@flavor", Package: "a-1", Deps: []string{"devel/b"}, ExpectedNames: map[string]string{"devel/b": "b-1"}}
	if err := cache.remember(task); err != nil {
		t.Fatal(err)
	}
	task.Deps[0] = "b-1"
	if err := cache.save(); err != nil {
		t.Fatal(err)
	}
	cache.db.Close()
	cache = p.metadataCache(t.Context())
	if cache == nil {
		t.Fatal("cache missing")
	}
	defer cache.db.Close()
	task.Deps[0] = "devel/b"
	if hit, ok := cache.lookup(task.Origin); !ok || !reflect.DeepEqual(hit, task) {
		t.Fatalf("stale cached task %#v", hit)
	}
	l.MakeConf = []byte("OPTIONS_SET=FOO")
	if key := p.metadataKey(t.Context()); key == cache.key || key == "" {
		t.Fatal("make.conf omitted")
	}
	l.MakeConf = nil
	write(l.Options+"/options", "OPTIONS_SET=BAR")
	if key := p.metadataKey(t.Context()); key == cache.key || key == "" {
		t.Fatal("options omitted")
	}
	write(l.Ports+"/Makefile", "dirty")
	if p.metadataKey(t.Context()) != "" {
		t.Fatal("dirty tree cached")
	}
	run("commit", "-qam", "change")
	if key := p.metadataKey(t.Context()); key == "" || key == cache.key {
		t.Fatal("new revision")
	}
	hooks := filepath.Join(l.Settings.Registry, "hooks")
	if err := os.Mkdir(hooks, 0755); err != nil {
		t.Fatal(err)
	}
	write(hooks+"/gather_port_vars.sh", "")
	if p.metadataKey(t.Context()) != "" {
		t.Fatal("metadata hook cached")
	}
}

func BenchmarkPortMetadata(b *testing.B) {
	db, err := storage.Open(b.TempDir(), "j-t", true)
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	c := metadataCache{db: db, key: "fixture", arch: "amd64", revision: "revision"}
	for i := range 1000 {
		job := engine.Task{Origin: fmt.Sprintf("cat/a%d", i), Package: fmt.Sprintf("a%d-1", i), Deps: []string{"cat/b", "cat/c"}, Runtime: []string{"cat/b"}, Options: []string{"TEST=on"}, Distfiles: []string{"source.tar.gz"}, Subpackages: map[string]string{"doc": "a-doc-1"}}
		if err = c.remember(job); err != nil {
			b.Fatal(err)
		}
	}
	// The fixture stands in for make -V so we can measure cache I/O
	// on hosts without a FreeBSD jail. Exclude clearing the previous run.
	b.Run("Cold1000", func(b *testing.B) {
		for range b.N {
			b.StopTimer()
			if _, err := db.Exec("DELETE FROM port_metadata"); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			cold := metadataCache{db: db, key: c.key, arch: c.arch, revision: c.revision}
			for _, task := range c.entries {
				if _, ok := cold.lookup(task.Origin); ok {
					b.Fatal("unexpected cache hit", task.Origin)
				}
				if err := cold.remember(task); err != nil {
					b.Fatal(err)
				}
			}
			if err := cold.save(); err != nil {
				b.Fatal(err)
			}
		}
	})
	if err = c.save(); err != nil {
		b.Fatal(err)
	}
	b.Run("Update1000", func(b *testing.B) {
		for range b.N {
			if err := c.save(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Warm1000", func(b *testing.B) {
		for range b.N {
			for _, task := range c.entries {
				if got, hit := c.lookup(task.Origin); !hit || got.Package != task.Package {
					b.Fatal(task.Origin, hit)
				}
			}
		}
	})
}

func TestResumePolicy(t *testing.T) {
	l := &Layout{Settings: config.Settings{Registry: t.TempDir(), FetchBranch: "latest"}}
	p := Pool{layout: l, Selectors: config.Options{Jail: "j", Tree: "t"}}
	s := Selection{Origins: []string{"cat/a"}}
	inputs := func() storage.Inputs {
		t.Helper()
		in, err := p.BuildInputs(s)
		if err != nil {
			t.Fatal(err)
		}
		return in
	}
	first := inputs()
	l.Settings.Workers = 8
	l.Settings.TrackRemaining = true
	if next := inputs(); !reflect.DeepEqual(first, next) {
		t.Fatal("reporting or parallelism changed build identity")
	}
	l.Settings.FetchBranch = "quarterly"
	if next := inputs(); next.Policy == first.Policy {
		t.Fatal("fetch branch omitted")
	}
	l.Settings.FetchBranch = "latest"
	s.SkipRecursive = true
	if next := inputs(); next.Policy == first.Policy {
		t.Fatal("rebuild policy omitted")
	}
}
