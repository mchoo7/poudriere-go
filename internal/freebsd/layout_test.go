package freebsd

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"poudriere/internal/engine"
)

// Exercise the lifecycle with simulated commands. Only the temporary work
// directory is real. Never invoke host mount, jail or ZFS tools in unit tests.
func TestIsolated(t *testing.T) {
	for _, scenario := range []string{"copy", "zfs", "mount-failed", "stop-failed", "cancel", "clone-failed", "unmount-failed"} {
		t.Run(scenario, func(t *testing.T) {
			work := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls []string
			cmd := func(c context.Context, out, stderr io.Writer, bin string, args ...string) error {
				if c.Err() != nil {
					t.Fatal("cleanup received cancelled context")
				}
				calls = append(calls, filepath.Base(bin)+" "+strings.Join(args, " "))
				switch bin {
				case "/sbin/zfs":
					if scenario == "clone-failed" && args[0] == "clone" {
						return errors.New("failed clone")
					}
					if args[0] == "clone" {
						return os.Mkdir(strings.TrimPrefix(args[2], "mountpoint="), 0755)
					}
				case "/sbin/mount":
					if scenario == "mount-failed" && strings.HasSuffix(args[len(args)-1], "/packages") {
						return errors.New("mount error")
					}
				case "/sbin/umount":
					if scenario == "unmount-failed" {
						return errors.New("busy")
					}
				case jail:
					if scenario == "stop-failed" && args[0] == "-r" {
						return errors.New("busy")
					}
				}
				return nil
			}
			p, _ := newPool([]string{"test"}, cmd)
			p.copyTree = func(ctx context.Context, src, dst string) error { return os.Mkdir(dst, 0755) }
			p.layout = &Layout{Work: work, Base: "/test", Ports: "/ports", Distfiles: "/cache", Packages: "/output"}
			if scenario == "zfs" || scenario == "clone-failed" {
				p.layout.Dataset = "pool/jails/j"
			}
			started := false
			err := p.withJail(ctx, 1, func(name string) error {
				started = true
				if scenario == "cancel" {
					cancel()
					return ctx.Err()
				}
				return nil
			})
			log := strings.Join(calls, "\n")
			entries, _ := os.ReadDir(work)
			if scenario == "stop-failed" {
				if !errors.Is(err, engine.ErrBuilder) || len(entries) != 1 || !strings.HasSuffix(log, "jail -r test") {
					t.Fatal(log, entries, err)
				}
				return
			}
			if scenario == "unmount-failed" {
				if !errors.Is(err, engine.ErrBuilder) || len(entries) != 1 || strings.Count(log, "umount ") != 1 || strings.Contains(log, "chflags ") {
					t.Fatal(log, entries, err)
				}
				return
			}
			if scenario == "clone-failed" {
				if !errors.Is(err, engine.ErrBuilder) || started || len(entries) != 0 || strings.Count(log, "zfs destroy") != 1 || !strings.Contains(log, "zfs destroy pool/jails/j@") {
					t.Fatal(log, entries, err)
				}
				return
			}
			if len(entries) != 0 {
				t.Fatalf("leaked builder: %v", entries)
			}
			if scenario == "mount-failed" {
				if started || !errors.Is(err, engine.ErrBuilder) || strings.Count(log, "umount ") != 2 {
					t.Fatal(log, err)
				}
				return
			}
			if !started || strings.Count(log, "umount ") != 4 || !strings.Contains(log, "jail -r test\numount ") {
				t.Fatal(log, err)
			}
			if scenario == "cancel" {
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if scenario == "zfs" && (!strings.Contains(log, "zfs clone") || strings.Count(log, "zfs destroy") != 2 || !strings.HasPrefix(calls[len(calls)-1], "zfs destroy pool/jails/j@")) {
				t.Fatal(log)
			}
		})
	}
}

func TestTestportPrivateBuilderHooks(t *testing.T) {
	p, err := newPool([]string{"test"}, func(context.Context, io.Writer, io.Writer, string, ...string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	p.Testport = true
	p.Selectors.Jail, p.Selectors.Tree = "test", "default"
	p.copyTree = func(ctx context.Context, src, dst string) error { return os.Mkdir(dst, 0755) }
	p.layout = &Layout{Work: t.TempDir(), Base: "/test", Ports: "/ports", Distfiles: "/cache", Packages: "/output", Task: &engine.Task{Test: true}}
	p.layout.Settings.Data = t.TempDir()
	link := p.layout.Settings.Data + "/.m/test-default/01"
	var order []string
	p.Hook = func(name string, id int, args ...string) error {
		root, err := os.Readlink(link)
		if name != "builder" || id != 1 || args[1] != "01" || args[2] != link || err != nil || root != p.layout.workerRoot {
			t.Fatalf("builder hook %s %d %v, link %q: %v", name, id, args, root, err)
		}
		order = append(order, args[0])
		return nil
	}
	err = p.withBuilder(t.Context(), 1, func(string) error {
		order = append(order, "test")
		return nil
	})
	if err != nil || strings.Join(order, " ") != "start test stop" {
		t.Fatal(order, err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatal("builder link left behind", err)
	}
}

func TestRejectSymlinkMountTarget(t *testing.T) {
	r := t.TempDir()
	if err := os.Symlink(t.TempDir(), r+"/usr"); err != nil {
		t.Fatal(err)
	}
	if prepareDirs(r) == nil {
		t.Fatal("allowed external jail mountpoint")
	}
}

func TestOverlayMoved(t *testing.T) {
	ports, err := filepath.Abs("../../test-ports")
	if err != nil {
		t.Fatal(err)
	}
	reg := t.TempDir()
	if err = os.MkdirAll(reg+"/ports/omnibus", 0755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(reg+"/ports/omnibus/mnt", []byte(ports+"/omnibus\n"), 0600); err != nil {
		t.Fatal(err)
	}
	p := Pool{layout: &Layout{Ports: ports + "/default"}}
	if err := p.Trees(reg, []string{"omnibus"}); err != nil {
		t.Fatal(err)
	}
	for _, flavor := range []string{"optional", "optional2"} {
		got, err := p.moved("misc/freebsd-release-manifests-OLD-MOVED@" + flavor)
		want := "misc/freebsd-release-manifests@default"
		if flavor == "optional2" {
			want = "misc/freebsd-release-manifests@bar"
		}
		if err != nil || got != want {
			t.Fatal(err, got)
		}
	}
	p.layout.Moved["misc/a"] = "misc/b"
	p.layout.Moved["misc/b"] = "misc/a"
	if _, err := p.moved("misc/a"); err == nil {
		t.Fatal("accepted cyclic MOVED")
	}
}

func TestRecoveryOwnership(t *testing.T) {
	dir := t.TempDir()
	work := dir + "/pdgo-42"
	if err := os.MkdirAll(work+"/root", 0700); err != nil {
		t.Fatal(err)
	}
	var calls []string
	p := Pool{layout: &Layout{Base: "/base", Work: dir}, cmd: func(ctx context.Context, out, stderr io.Writer, bin string, args ...string) error {
		calls = append(calls, bin)
		if bin == jls {
			io.WriteString(out, "pdgo_23_01 /different\n")
		}
		return nil
	}}
	lock, err := p.lease(work, "pdgo_23_01")
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Recover(t.Context()); err != nil || len(calls) != 0 {
		t.Fatal("touched a live worker", err, calls)
	}
	lock.Close()
	if err = p.Recover(t.Context()); err == nil || len(calls) != 1 || calls[0] != jls {
		t.Fatal("touched an unrelated jail", err, calls)
	}
}

func TestMemoryDiskTeardown(t *testing.T) {
	const mount = "/dev/md12 /work/wrkdirs ufs rw 0 0\n"
	for _, tc := range []struct {
		name, table             string
		failUnmount, wantDetach bool
	}{
		{"worker", "/dev/md1 /other ufs rw 0 0\n" + mount, false, true},
		{"busy", mount, true, false},
		{"missing", "/dev/md1 /other ufs rw 0 0\n", false, false},
		{"partition", "/dev/md12p1 /work/wrkdirs ufs rw 0 0\n", false, false},
		{"foreign", "/dev/md12 /work/wrkdirs nullfs rw 0 0\n", false, false},
		{"ambiguous", mount + mount, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := t.TempDir()
			var unmounted, detached bool
			p := Pool{cmd: func(_ context.Context, out, _ io.Writer, bin string, args ...string) error {
				switch bin {
				case "/sbin/mount":
					_, err := io.WriteString(out, strings.ReplaceAll(tc.table, "/work/wrkdirs", dst))
					return err
				case "/sbin/umount":
					if tc.failUnmount {
						return errors.New("busy")
					}
					if !tc.wantDetach || strings.Join(args, " ") != dst {
						t.Fatal("unexpected umount", args)
					}
					unmounted = true
				case "/sbin/mdconfig":
					if !unmounted || strings.Join(args, " ") != "-d -u 12" {
						t.Fatal("unexpected detach", args)
					}
					detached = true
				default:
					t.Fatal(bin)
				}
				return nil
			}}
			err := p.unmountMFS(t.Context(), dst)
			if (err == nil) != tc.wantDetach || detached != tc.wantDetach {
				t.Fatal(err, detached)
			}
		})
	}
}

func TestTransientUnmount(t *testing.T) {
	for _, replace := range []bool{false, true} {
		dir := filepath.Join(t.TempDir(), "root")
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
		calls := 0
		p := Pool{cmd: func(_ context.Context, _ io.Writer, stderr io.Writer, name string, args ...string) error {
			calls++
			if name != "/sbin/umount" || len(args) != 1 || args[0] != dir {
				t.Fatal(name, args)
			}
			if calls > 1 {
				return nil
			}
			if replace {
				if err := os.Rename(dir, dir+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(dir, 0755); err != nil {
					t.Fatal(err)
				}
			}
			io.WriteString(stderr, "Device busy")
			return errors.New("exit status 1")
		}}
		if err := p.unmount(t.Context(), dir); replace && (err == nil || calls != 1) || !replace && (err != nil || calls != 2) {
			t.Fatal(err, calls)
		}
	}
}

func TestCompatInterpreter(t *testing.T) {
	d := t.TempDir()
	if err := os.WriteFile(d+"/lookup", []byte("#!/bin/sh\ntest \"$2\" = arm || exit 1\necho 'interpreter: /usr/local/bin/qemu-arm-static'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if got := compatInterpreter(d+"/lookup", "arm64.aarch64", d); got != "" {
		t.Fatal(got)
	}
	if err := os.Mkdir(d+"/libexec", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d+"/libexec/ld-elf32.so.1", nil, 0555); err != nil {
		t.Fatal(err)
	}
	if got := compatInterpreter(d+"/lookup", "arm64.aarch64", d); got != "/usr/local/bin/qemu-arm-static" {
		t.Fatal(got)
	}
	if got := compatInterpreter(d+"/lookup", "amd64", d); got != "" {
		t.Fatal(got)
	}
}
