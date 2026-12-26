package freebsd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"poudriere/internal/engine"
)

func (p *Pool) GitInfo(ctx context.Context) (hash, dirty string) {
	if p.layout == nil {
		return
	}
	l := p.layout
	if _, e := exec.LookPath(l.Settings.GitCommand); e != nil {
		return
	}
	p.dirtyPorts = map[string]bool{}
	if _, e := os.Stat(filepath.Join(l.Ports, ".git")); e != nil {
		return
	}
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, l.Settings.GitCommand, append([]string{"-C", l.Ports}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
		data, err := cmd.Output()
		return string(data), err
	}
	hash, err := git("-c", "core.abbrev=no", "log", "-1", "--format=%h", ".")
	hash = strings.TrimSpace(hash)
	if err != nil || hash == "" || strings.ContainsAny(hash, "\r\n") {
		return "", ""
	}
	dirty = "unknown"
	if l.Settings.DirtyCheck {
		if changes, err := git("-c", "core.fileMode=off", "-c", "status.renames=false", "status", "--ignored", "--porcelain", "-z", "."); err == nil {
			p.dirtyPorts = dirtyDirectories(changes)
			dirty = "no"
			if p.dirtyPorts["."] {
				dirty = "yes"
			}
		}
	}
	return hash, dirty
}

func (p *Pool) portlint(ctx context.Context, t engine.Task) error {
	path, _, _ := strings.Cut(t.Origin, "@")
	tr, ok := p.layout.locate(path)
	if !ok {
		return fmt.Errorf("cannot find %s for portlint", path)
	}
	_, pkg := t.Display()
	logs, err := os.OpenRoot(filepath.Join(p.LogDir, "logs"))
	if err != nil {
		return err
	}
	defer logs.Close()
	file, err := logs.OpenFile(pkg+".portlint.log", os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0644)
	if err != nil {
		return err
	}
	defer file.Close()
	cmd := exec.CommandContext(ctx, "portlint", "-C")
	cmd.Dir = filepath.Join(tr.source, path)
	cmd.Env = append(os.Environ(), "PORTSDIR="+p.layout.Ports)
	cmd.Stdout, cmd.Stderr = io.MultiWriter(file, os.Stdout), os.Stderr
	err = cmd.Run()
	var status *exec.ExitError
	if errors.As(err, &status) {
		return ctx.Err()
	} // advisory check
	return err
}

var unrelatedFile = regexp.MustCompile(`(\.sw[p-z]|\.orig|\.rej|~|,v)$`)

// git status -z preserves spaces and embedded newlines in filenames.
func dirtyDirectories(status string) map[string]bool {
	dirty := map[string]bool{}
	for entry := range strings.SplitSeq(status, "\x00") {
		if len(entry) < 4 || unrelatedFile.MatchString(entry) {
			continue
		}
		name := entry[3:]
		dir := "."
		if parts := strings.SplitN(name, "/", 3); len(parts) == 3 {
			dir = parts[0] + "/" + parts[1]
		}
		if entry[:2] == "??" || entry[:2] == "!!" {
			if strings.Contains(name, "/work/") {
				continue
			}
			if !strings.Contains(name, "Makefile.local") && (dir == "." || !strings.Contains(name, "/files/")) {
				continue
			}
			dirty["."] = true
		}
		dirty[dir] = true
	}
	return dirty
}
