package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"poudriere/internal/config"
	"poudriere/internal/engine"
	"poudriere/internal/freebsd"
)

// The configuration and hook directories are trusted, just as they are for
// the original CLI. Port metadata is passed as arguments, never shell input.
func (b buildOptions) hooks(ctx context.Context, c config.Settings, packages string) engine.Hook {
	master := b.Master()
	log := filepath.Join(c.Data, "logs/bulk", master, b.name)
	buildURL, logURL := "", ""
	kind := ""
	if b.buildHook {
		kind = "bulk"
	} else {
		log = ""
	}
	if c.URL != "" && b.buildHook {
		buildURL = c.URL + "/build.html?mastername=" + master + "&build=" + strings.ReplaceAll(b.name, "+", "%2b")
		logURL = c.URL + "/data/" + master + "/" + b.name + "/logs"
	}
	env := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin:/usr/local/sbin:/usr/local/bin"}
	env = append(env, c.HookEnvironment...)
	env = append(env,
		"BUILD_URL="+buildURL, "LOG_URL="+logURL, "LOG="+log,
		"POUDRIERE_BUILD_TYPE="+kind, "POUDRIERED="+c.Registry, "POUDRIERE_DATA="+c.Data,
		"MASTERNAME="+master, "MASTERMNT="+b.mount, "BUILDNAME="+b.name, "JAILNAME="+b.Jail,
		"PTNAME="+b.Tree, "SETNAME="+b.Set, "PACKAGES="+packages,
		"PACKAGES_ROOT="+c.PackageDir(master), "VERBOSE="+strconv.Itoa(b.Verbose),
	)
	root := filepath.Join(c.Registry, "hooks")
	// Parallel builder start and stop hooks each append their own IDs.
	env = env[:len(env):len(env)]
	return func(name string, id int, args ...string) error {
		dirs := []string{root}
		plugins, err := os.ReadDir(filepath.Join(root, "plugins"))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, plugin := range plugins {
			if plugin.IsDir() && !strings.HasPrefix(plugin.Name(), ".") {
				dirs = append(dirs, filepath.Join(root, "plugins", plugin.Name()))
			}
		}
		job := ""
		if id > 0 {
			job = fmt.Sprintf("%02d", id)
		}
		for _, dir := range dirs {
			path := filepath.Join(dir, name+".sh")
			st, err := os.Stat(path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if !st.Mode().IsRegular() {
				continue
			}
			parent := ctx
			if args[0] == "crashed" || args[0] == "stop" {
				parent = context.WithoutCancel(ctx)
			}
			command := exec.CommandContext(parent, "/bin/sh", append([]string{path}, args...)...)
			command.Dir = "/tmp"
			command.WaitDelay = 5 * time.Second
			command.Env = append(env, "MY_JOBID="+job, "MY_BUILDER_ID="+job)
			command.Stdout, command.Stderr = os.Stdout, os.Stderr
			if err := command.Run(); err != nil {
				return fmt.Errorf("Hook %s for '%s:%s' returned non-zero", path, name, args[0])
			}
		}
		return nil
	}
}

func (b *buildOptions) jailHooks(ctx context.Context, c config.Settings) freebsd.JailHooks {
	return func(root string) engine.Hook {
		b.mount = root
		return b.hooks(ctx, c, c.PackageDir(b.Master()))
	}
}

func (b *buildOptions) withMaster(ctx context.Context, pool *freebsd.Pool, c config.Settings, fn func() error) error {
	entries, err := os.ReadDir(filepath.Join(c.Registry, "hooks"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(entries) == 0 && !b.buildHook {
		return fn()
	}
	return pool.WithReference(ctx, b.jailHooks(ctx, c), fn)
}

func hookStage(h engine.Hook, name string, fn func() error) error {
	if err := h(name, 0, "start"); err != nil {
		return err
	}
	if err := fn(); err != nil {
		return err
	}
	return h(name, 0, "stop")
}

func masterMount(c config.Settings, master string, dry bool) string {
	mount := c.MasterMount(master)
	id := filepath.Base(filepath.Dir(mount))
	if c.ForceMountHash || id != strings.ReplaceAll(master, ":", "_") {
		terminal(c.Colors).notice("[00:00:00]", c.Colors.Warn, "Warning", fmt.Sprintf("MASTERNAME '%s' too long for mounting, using hashed version of '%s'", master, id), dry)
	}
	return mount
}
